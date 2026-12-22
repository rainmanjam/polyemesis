package recording

import (
	"os"
	"path/filepath"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
)

// Which files are still being written, however long ago they started.
//
// The live window (liveSegments) is keyed on started_at, which never moves. That
// fits the recorder, which rolls over every segment length, and not a file
// destination, which writes one file for as long as it runs: hours in, it had
// aged out of the window and the size cap, the age limit and the delete button
// could all unlink it under FFmpeg. So two more facts protect a file, on top of
// the window: a running writer reports it, or it was modified moments ago.
//
// Both are needed. The report covers a writer that has stalled and still holds
// the file open; the modification time covers a manager nobody has wired.

// writeGrace is how long after its last modification a file still counts as
// being written.
const writeGrace = liveSegmentSlack

// WithWriterProbe supplies the files that running writers hold open right now,
// as paths or bare names. See SetWriterProbe.
func WithWriterProbe(fn func() []string) Option {
	return func(m *Manager) { m.SetWriterProbe(fn) }
}

// SetWriterProbe is WithWriterProbe for a manager that already exists. The
// recordings directory is shared, so the probe must answer for every programme,
// not only the one this manager belongs to. nil removes it.
func (m *Manager) SetWriterProbe(fn func() []string) {
	if fn == nil {
		m.writerProbe.Store(nil)
		return
	}
	m.writerProbe.Store(&fn)
}

// reportedWriting is the probe's answer as bare names, which is what the index
// holds.
func (m *Manager) reportedWriting() map[string]bool {
	out := map[string]bool{}
	if fn := m.writerProbe.Load(); fn != nil {
		for _, p := range (*fn)() {
			out[filepath.Base(p)] = true
		}
	}
	return out
}

func (m *Manager) modifiedRecently(name string, now time.Time) bool {
	path, err := m.Resolve(name)
	if err != nil {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && now.Sub(info.ModTime()) < writeGrace
}

// protectWritten adds to live every recording that is still being written.
func (m *Manager) protectWritten(live map[string]bool, recs []db.Recording, now time.Time) {
	reported := m.reportedWriting()
	for _, r := range recs {
		if reported[r.Filename] || m.modifiedRecently(r.Filename, now) {
			live[r.Filename] = true
		}
	}
}

// LiveSet is the package's LiveSet plus every file still being written, so
// offload leaves alone what Sweep would.
func (m *Manager) LiveSet(recs []db.Recording, segmentSeconds int, now time.Time) map[string]bool {
	live := LiveSet(recs, segmentSeconds, now)
	m.protectWritten(live, recs, now)
	return live
}
