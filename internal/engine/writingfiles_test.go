package engine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/supervisor"
)

// A file destination that has stalled holds its file open while the file's
// modification time stands still. The recording managers ask the engines which
// files are open, so the size sweep leaves it alone until the destination
// stops.
//
// Built through NewManager and newEngineFor, which is where the probe is wired.
func TestAStalledFileDestinationSurvivesTheSizeSweepUntilItStops(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The stand-in child stays up and writes nothing: a stalled writer.
	t.Setenv(engineFakeChildCaptionTap, "hold")

	for _, which := range []string{"the manager's", "the engine's own"} {
		t.Run(which+" recording manager", func(t *testing.T) {
			m, store := managerFixture(t)
			m.tools = &ffmpeg.Tools{FFmpeg: self, FFprobe: m.tools.FFprobe}
			src := addSource(t, store, "main")
			e, err := m.newEngineFor(src.ID)
			if err != nil {
				t.Fatalf("newEngineFor: %v", err)
			}
			m.publishEngine(src.ID, e)
			rm := m.recman
			if which == "the engine's own" {
				rm = e.recman
			}

			row := testDestination(0, nil)
			row.Name, row.Kind, row.URL, row.StreamKey = "archive", db.DestFile, "archive.mkv", ""
			row.Profile = mixProfile(0)
			row.SourceID = &src.ID
			row, err = store.CreateDestination(row)
			if err != nil {
				t.Fatalf("CreateDestination: %v", err)
			}
			e.startDestinations(map[int64]destPlan{row.ID: planFor(t, e, row)})
			d := destOf(e, row.ID)
			if d == nil || d.proc == nil {
				t.Fatalf("the destination did not start: %+v", d)
			}
			eventually(t, "the child to run", 10*time.Second, func() bool {
				return d.proc.Status().State == supervisor.StateRunning
			})

			// What FFmpeg would have written an hour ago, and a newer file so
			// that this one is not spared for being the newest.
			dir := m.cfg.RecordingsDir()
			old := time.Now().Add(-time.Hour)
			write := func(name string, mod time.Time) string {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, make([]byte, 1<<20), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, mod, mod); err != nil {
					t.Fatal(err)
				}
				return path
			}
			open := write(filepath.Base(d.argv.target()), old)
			write("newer.mkv", old.Add(time.Minute))
			if _, err := rm.Scan(); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			sweep := func() {
				if _, err := rm.Sweep(db.RecordingSettings{MaxGB: 0.000001, SegmentSeconds: 60}); err != nil {
					t.Fatalf("Sweep: %v", err)
				}
			}
			sweep()
			if _, err := os.Stat(open); err != nil {
				t.Fatalf("the sweep removed a file a running destination holds open: %v", err)
			}

			// Still listed while its teardown is held up, and while the engine
			// that runs it is shutting down.
			rec := newReloadRecorder()
			e.reloadRec.Store(rec)
			rec.mu.Lock()
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				if which == "the engine's own" {
					e.stopDestinations(map[int64]destPlan{})
				} else {
					m.Stop()
				}
			}()
			eventually(t, "the destination to leave the running set", 10*time.Second, func() bool {
				return destOf(e, row.ID) == nil
			})
			listed := slices.Contains(m.WritingFiles(), open)
			rec.mu.Unlock()
			<-stopped
			if !listed {
				t.Error("a destination being torn down is not listed, though its FFmpeg is still up")
			}

			if got := m.WritingFiles(); len(got) != 0 {
				t.Errorf("still listed after it stopped: %v", got)
			}
			sweep()
			if _, err := os.Stat(open); !os.IsNotExist(err) {
				t.Errorf("the file is not removable after the destination stopped: %v", err)
			}
		})
	}
}
