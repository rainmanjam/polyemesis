package recording

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
)

// setModTime backdates a file, which is how a writer that stopped looks on disk.
func setModTime(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// longDestinationFile builds a file destination that has been writing for three
// hours, the way production gets there: the scan first indexes the output while
// its mtime is old (which fixes started_at for good), the writer appends, and a
// later scan updates only the size. A newer recorder segment sits beside it, so
// the newest-segment floor is not what protects the file.
func longDestinationFile(t *testing.T, m *Manager, dir string, store *db.DB, name string) db.Recording {
	t.Helper()
	if _, err := store.CreateDestination(&db.Destination{Name: "booth", Kind: db.DestFile, URL: "booth.mkv"}); err != nil {
		t.Fatalf("create file destination: %v", err)
	}
	now := time.Now()
	path := writeFile(t, dir, name, 2048)
	setModTime(t, path, now.Add(-3*time.Hour))
	newer := writeSegments(t, dir, now, []time.Duration{90 * time.Minute}, nil)
	setModTime(t, filepath.Join(dir, newer[0]), now.Add(-80*time.Minute))
	if _, err := m.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	writeFile(t, dir, name, 4096)
	if _, err := m.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	r := indexed(t, store, name)
	if age := time.Since(r.StartedAt); age < 2*time.Hour {
		t.Fatalf("started_at moved: %s old, want about 3h", age)
	}
	return r
}

func indexed(t *testing.T, store *db.DB, name string) db.Recording {
	t.Helper()
	recs, err := store.ListRecordings()
	if err != nil {
		t.Fatalf("list recordings: %v", err)
	}
	for _, r := range recs {
		if r.Filename == name {
			return r
		}
	}
	t.Fatalf("%s is not indexed", name)
	return db.Recording{}
}

// longFileNames are the two names a file destination writes: its own, and the
// one ResolveForWrite rolls over to.
var longFileNames = []string{"booth.mkv", "booth-20240115-100000.mkv"}

var sweepRules = []struct {
	name     string
	settings db.RecordingSettings
}{
	{"size cap", db.RecordingSettings{MaxGB: 1.0 / (1 << 30)}},
	{"age limit", db.RecordingSettings{MaxAgeHours: 1}},
}

// A long file destination output was unlinked while FFmpeg was writing it: it
// ages out of the window keyed on started_at, which never moves.
func TestSweepKeepsALongFileStillBeingWritten(t *testing.T) {
	for _, rule := range sweepRules {
		for _, name := range longFileNames {
			t.Run(rule.name+"/"+name, func(t *testing.T) {
				m, dir, store := newManager(t)
				longDestinationFile(t, m, dir, store, name)
				path := filepath.Join(dir, name)

				if _, err := m.Sweep(rule.settings); err != nil {
					t.Fatalf("sweep: %v", err)
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("the sweep unlinked %s while it was being written: %v", name, err)
				}

				// The writer stops; retention must still apply to the file.
				setModTime(t, path, time.Now().Add(-10*time.Minute))
				if _, err := m.Sweep(rule.settings); err != nil {
					t.Fatalf("sweep: %v", err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("%s is no longer being written and was not swept (%v)", name, err)
				}
			})
		}
	}
}

func TestDeleteRefusesALongFileStillBeingWritten(t *testing.T) {
	for _, name := range longFileNames {
		t.Run(name, func(t *testing.T) {
			m, dir, store := newManager(t)
			r := longDestinationFile(t, m, dir, store, name)
			path := filepath.Join(dir, name)

			if err := m.Delete(r.ID); !errors.Is(err, ErrSegmentLive) {
				t.Fatalf("Delete(%s) = %v, want ErrSegmentLive", name, err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("refused and removed the file anyway: %v", err)
			}
			setModTime(t, path, time.Now().Add(-10*time.Minute))
			if err := m.Delete(r.ID); err != nil {
				t.Fatalf("Delete(%s) after the writer stopped: %v", name, err)
			}
		})
	}
}

// A stalled writer touches nothing, so only its report protects the file it
// still holds open. The report is a full path, as the engine holds it.
func TestAReportedFileIsProtectedHoweverOldItsModTime(t *testing.T) {
	for _, rule := range sweepRules {
		t.Run(rule.name, func(t *testing.T) {
			m, dir, store := newManager(t)
			r := longDestinationFile(t, m, dir, store, "booth.mkv")
			path := filepath.Join(dir, "booth.mkv")
			setModTime(t, path, time.Now().Add(-time.Hour))
			writing := []string{path}
			m.SetWriterProbe(func() []string { return writing })

			if _, err := m.Sweep(rule.settings); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if err := m.Delete(r.ID); !errors.Is(err, ErrSegmentLive) {
				t.Fatalf("Delete = %v, want ErrSegmentLive", err)
			}
			recs, err := store.ListRecordings()
			if err != nil {
				t.Fatal(err)
			}
			if !m.LiveSet(recs, 60, time.Now())["booth.mkv"] {
				t.Fatal("LiveSet does not name the reported file, so offload would take it")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("the reported file is gone: %v", err)
			}

			writing = nil
			if m.LiveSet(recs, 60, time.Now())["booth.mkv"] {
				t.Fatal("LiveSet still names a file nobody is writing")
			}
			if _, err := m.Sweep(rule.settings); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("the writer stopped and the file was not swept (%v)", err)
			}
		})
	}
}

// A report outranks the recording-off exemption: a destination named like a
// recorder segment is still open.
func TestAReportedRecorderNamedFileIsNotDeletable(t *testing.T) {
	m, dir, store := newManager(t)
	setRecording(t, store, false)
	name := segmentName(time.Now().Add(-5 * time.Hour))
	setModTime(t, writeFile(t, dir, name, 16), time.Now().Add(-5*time.Hour))
	if _, err := m.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	WithWriterProbe(func() []string { return []string{name} })(m)
	if err := m.Delete(indexed(t, store, name).ID); !errors.Is(err, ErrSegmentLive) {
		t.Fatalf("Delete = %v, want ErrSegmentLive", err)
	}
	m.SetWriterProbe(nil)
	if err := m.Delete(indexed(t, store, name).ID); err != nil {
		t.Fatalf("Delete with no probe: %v", err)
	}
}
