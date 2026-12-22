package engine

import (
	"maps"
	"path/filepath"
	"slices"

	"github.com/rainmanjam/polyemesis/internal/supervisor"
)

// WritingFiles lists the recordings that running file destinations hold open,
// in every programme. It is the recording managers' writer probe: the
// recordings directory is shared, and a writer that has stalled stops moving
// its file's modification time while still holding it.
//
// Engines still stopping are asked too, as RecorderRunning asks them.
//
// LOCKS: m.mu, released, then one e.mu at a time, released, then the argv's
// and the process's own. Never reconcileMu or syncMu, so the caller must hold
// none of m.mu and e.mu and may hold anything else.
func (m *Manager) WritingFiles() []string {
	m.mu.RLock()
	engines := slices.AppendSeq(slices.Collect(maps.Values(m.engines)), maps.Keys(m.stopping))
	m.mu.RUnlock()
	var out []string
	for _, e := range engines {
		out = append(out, e.writingFiles()...)
	}
	return out
}

// writingFiles is one engine's part of WritingFiles. A destination that has
// left e.dests may still be writing: retiring ones until their teardown ends,
// draining ones for as long as the delayed tail plays, and closing ones while
// the engine shuts down.
//
// Only primaries: wantsBackup allows a redundant output to RTMP alone, so no
// backup writes a file.
func (e *Engine) writingFiles() []string {
	dir, err := filepath.Abs(e.cfg.RecordingsDir())
	if err != nil {
		return nil
	}
	e.mu.RLock()
	dests := slices.Concat(
		slices.Collect(maps.Values(e.dests)),
		slices.Collect(maps.Values(e.retiring)),
		slices.Collect(maps.Values(e.draining)),
		e.closing)
	e.mu.RUnlock()

	var out []string
	for _, d := range dests {
		if d == nil || d.row == nil || d.proc == nil || d.argv == nil || !destWritesAFile(d.row) {
			continue
		}
		// Stopped or given up: no child, so nothing is open.
		if st := d.proc.Status().State; st == supervisor.StateStopped || st == supervisor.StateFailed {
			continue
		}
		path := d.argv.target()
		if abs, err := filepath.Abs(path); err == nil && filepath.Dir(abs) == dir {
			out = append(out, abs)
		}
	}
	return out
}
