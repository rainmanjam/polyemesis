package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/livevolume"
	"github.com/rainmanjam/polyemesis/internal/routing"
	"github.com/rainmanjam/polyemesis/internal/supervisor"
)

// Live per-track gain and mute.
//
// A destination's graph carries one named volume stage per mixed track. A gain
// or mute edit changes only the levels of those stages, so it can be sent to
// the running FFmpeg on its command channel rather than restarting it. Three
// rules keep that safe:
//
//   - Persist first. The stored profile changes before anything is sent, so a
//     restart at any later point rebuilds the same levels.
//   - The graph a process respawns from is the one live application leaves
//     behind. A crash or reconnect after a live mute comes back muted.
//   - Only a change that is nothing but levels is live. Anything else (a track
//     added or removed, a normaliser flipped, a matrix cell moved) changes the
//     restart signature and restarts, as it always did.

// graphHolder is the compiled graph a destination process is spawned from.
// Respawns read it at spawn time, so the most recent live application is what
// every later spawn of that process uses.
type graphHolder struct {
	mu  sync.Mutex
	res routing.Result
	// built is the graph the most recent command line was built from, which is
	// the graph the child it started is running: a spawn reads its argv from
	// argv, and the argv is the only thing a spawn reads. Kept here, beside the
	// graph, so "is the running child stale" is a comparison of two things this
	// type owns and not a search through the child's argv for the graph.
	built string
}

func newGraphHolder(r routing.Result) *graphHolder {
	return &graphHolder{res: r}
}

func (g *graphHolder) get() routing.Result {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.res
}

// argv builds a command line from the graph as it stands and records which graph
// that was. Every spawn goes through here, the first one included.
func (g *graphHolder) argv(build func(routing.Result) []string) []string {
	g.mu.Lock()
	res := g.res
	g.built = res.FilterComplex
	g.mu.Unlock()
	return build(res)
}

// stale reports whether the graph a child was last built from carries a level
// other than the one the holder would build it with now: exactly the level a
// filter-graph reinit would bring back.
func (g *graphHolder) stale() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.built != "" && levelsDiffer(g.built, g.res.FilterComplex)
}

func (g *graphHolder) set(r routing.Result) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.res = r
}

// liveSetter is the one capability live application needs of a process.
// *supervisor.Process satisfies it; tests supply a fake.
type liveSetter interface {
	SetVolume(instance string, level float64) error
}

// levelsDiffer reports whether two graphs differ in the level of any named
// volume stage. Callers have already established that the graphs are equal
// once levels are masked; this only answers "did a level move".
func levelsDiffer(running, want string) bool {
	a := livevolume.Levels(running)
	b := livevolume.Levels(want)
	if len(a) != len(b) {
		return true
	}
	for name, v := range b {
		av, ok := a[name]
		if !ok || av != v {
			return true
		}
	}
	return false
}

// applyLiveLevels sends every level that moved from before to after to the
// running process, in a stable order. It stops at the first refusal and returns
// it, and the caller then restarts the process.
func applyLiveLevels(proc liveSetter, before, after string) error {
	a := livevolume.Levels(before)
	b := livevolume.Levels(after)
	names := make([]string, 0, len(b))
	for name := range b {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if av, ok := a[name]; ok && av == b[name] {
			continue
		}
		if err := proc.SetVolume(livevolume.Instance(name), b[name]); err != nil {
			return fmt.Errorf("%s: %w", livevolume.Instance(name), err)
		}
	}
	return nil
}

// liveNote is what the last reconcile did about a destination's levels. It is
// what the API reports, so an operator is told whether a change was applied
// live or by a restart, and why a restart was needed.
type liveNote struct {
	applied string // "live" or "restart"
	reason  string // set when applied is "restart" by fallback
}

// The two words a reconcile reports for how a change took effect, shared by
// every tier's reload event and by the API's `applied` answers. The console
// reads them from the generated wire contract (appliedStates).
const (
	// AppliedLive means the change reached a process that kept running.
	AppliedLive = "live"
	// AppliedRestart means a child process was replaced, or the value is stored
	// for the next start.
	AppliedRestart = "restart"
)

// copyNoEffect is said of a copy destination's level. Its audio passes through
// unchanged, so the level is stored and reaches nothing.
const copyNoEffect = "copy destinations pass audio through unchanged, so the level is stored and has no effect on this output"

// structuralRestart is said of a level change that arrived with a change a
// command cannot carry: a track added or removed, a normaliser that flipped, a
// matrix cell, an encoder or an upstream move.
const structuralRestart = "the change alters more than a level, so the destination was restarted with it"

// storedForNextStart is said of a level changed while a delayed destination has
// no FFmpeg to send it to.
const storedForNextStart = "no FFmpeg is running behind the broadcast delay, so the level is used when one next starts; the buffer is kept"

// copyPathOf reports whether a destination's argv ignores its graph. Such an
// output has no volume stage to move.
func copyPathOf(row *db.Destination) bool {
	return row.Audio.Copy && ffmpeg.DestKind(row.Kind) != ffmpeg.DestAudio
}

// liveCandidate is a kept destination whose only change is levels.
type liveCandidate struct {
	id int64
	d  *destination
	p  destPlan
}

// liveApplyTo sends a level-only change to a running process. The holder is
// updated FIRST, so any respawn from this point on is built with the new levels;
// the commands then bring the running process to the same state.
func liveApplyTo(proc liveSetter, holder *graphHolder, want routing.Result) error {
	if !ffmpeg.LiveCommandsSupported() {
		return errors.New("live gain is not verified on this platform")
	}
	if proc == nil || holder == nil {
		return errors.New("no running process to change")
	}
	before := holder.get()
	holder.set(want)
	return applyLiveLevels(proc, before.FilterComplex, want.FilterComplex)
}

// A LIVE LEVEL DOES NOT SURVIVE A FILTER-GRAPH REINIT, so the argv must carry it.
//
// A volume command changes only the graph that is running. When the decoded
// input format changes -- a failover from a 48 kHz ingest to a 44.1 kHz slate
// or playlist, or the ingest's next session arriving at another rate -- FFmpeg
// throws that graph away and builds a new one from its ARGV, and the level the
// process was spawned with comes back. Measured on FFmpeg 7.1.5 and 9.0.2: a
// track muted live (-91 dB) is back at full level (-18 dB) the moment the
// 44.1 kHz frames reach the graph (TestALiveMuteSurvivesAFormatChange).
//
// Re-sending the level at the switch does not repair it. The command lands
// when the feed is swapped, and the reinit happens later, when the new feed's
// first frames have crossed the relay and the destination's decoder, so the
// reinit wipes the re-sent level as well. Nothing at the default -loglevel
// reports the reinit (FFmpeg logs "Reconfiguring filter graph" at verbose), so
// there is no later moment to re-send at either. And -reinit_filter 0 is no
// way out: a real rate change then fails with "Changing audio frame properties
// on the fly is not supported" and the output stops.
//
// So the repair is to make the argv true. At every event that can change the
// decoded format, a running process whose argv levels differ from the levels
// it would now be spawned with (its holder) is restarted, and the respawn reads
// the holder. That costs one reconnect per destination per live change, at most:
// once the argv matches, every later reinit rebuilds the right level. A
// destination nobody has changed live is never touched.

// staleLevelProc is one process respawnStaleLevels will cycle.
type staleLevelProc struct {
	name string
	proc *supervisor.Process
}

// staleLevelProcs lists the running destination processes, primary and
// backup, whose argv levels differ from their holders'. The destinations are
// snapshotted under e.mu and their staleness judged outside it, since that
// takes the process's and the holder's own locks. Only noChildBehindDelay,
// which needs delay.due, asks a process its state under e.mu.
func (e *Engine) staleLevelProcs() []staleLevelProc {
	type cand struct {
		name   string
		proc   *supervisor.Process
		holder *graphHolder
	}
	var cands []cand
	e.mu.RLock()
	for _, d := range e.dests {
		if d == nil || d.row == nil || copyPathOf(d.row) {
			continue
		}
		// Not one with no child behind a delay: its holder is ahead of its
		// argv only until it spawns, and a restart would start it early.
		if d.proc != nil && d.graph != nil && !noChildBehindDelay(d, d.proc) {
			cands = append(cands, cand{d.row.Name, d.proc, d.graph})
		}
		if d.backup != nil && d.backupGraph != nil && !noChildBehindDelay(d, d.backup) {
			cands = append(cands, cand{d.row.Name + " (backup)", d.backup, d.backupGraph})
		}
	}
	e.mu.RUnlock()

	var out []staleLevelProc
	for _, c := range cands {
		if c.proc.Retired() || !c.holder.stale() {
			continue
		}
		out = append(out, staleLevelProc{name: c.name, proc: c.proc})
	}
	return out
}

// respawnStaleLevels restarts every destination process whose live levels a
// filter-graph reinit would revert (see above). why is the upstream event, for
// the log line. It never blocks its caller on a restart: the selector sweep and
// a process's state callback both call it, and a destination stop can take
// seconds. A process already being cycled for this reason is not cycled again.
func (e *Engine) respawnStaleLevels(why string) {
	for _, s := range e.staleLevelProcs() {
		e.levelRespawnMu.Lock()
		if e.levelRespawning[s.proc] {
			e.levelRespawnMu.Unlock()
			continue
		}
		if e.levelRespawning == nil {
			e.levelRespawning = map[*supervisor.Process]bool{}
		}
		e.levelRespawning[s.proc] = true
		e.levelRespawnMu.Unlock()

		e.log.Warn("restarting destination so a live level survives the upstream change",
			"dest", s.name, "event", why)
		go func(p *supervisor.Process) {
			defer func() {
				e.levelRespawnMu.Lock()
				delete(e.levelRespawning, p)
				e.levelRespawnMu.Unlock()
			}()
			ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
			defer cancel()
			// Counted: this is the output reconnecting, once per live change at
			// most, and the restart count and the storm signal are how an
			// operator finds a destination that does it on every failover.
			p.RestartCounted(ctx)
			e.publishStatus()
		}(s.proc)
	}
}

// onUpstreamState is the state callback of a process that publishes what
// destinations decode -- the primary and backup ingest listeners. Each spawn is
// a new streamer session, which may arrive at a new sample rate or channel
// layout without the selector's feed changing at all, so it is a format event.
func (e *Engine) onUpstreamState(s supervisor.Status) {
	if s.State == supervisor.StateRunning {
		e.respawnStaleLevels("the " + s.Name + " process started a new session")
	}
	e.onState(s)
}

// noChildBehindDelay reports whether p, one of d's processes, has no FFmpeg
// running behind a delay buffer: the buffer is still filling, or the process is
// between reconnects, held or given up. A level for it is only stored -- the
// next spawn reads the holder -- and restarting the destination to deliver one
// would throw the buffer away. Caller holds e.mu, which also orders the answer
// against delayDue: it marks the line due under that lock and starts after.
func noChildBehindDelay(d *destination, p *supervisor.Process) bool {
	if d.delay == nil {
		return false
	}
	if !d.delay.due {
		return true
	}
	st := p.Status().State
	return st != supervisor.StateRunning && st != supervisor.StateStarting
}

// fallbackReason is the operator-facing reason a live change became a restart.
func fallbackReason(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// liveBackup applies a level-only change to a backup process. It reports true
// when nothing more needs doing; false means the caller must restart the backup.
func (e *Engine) liveBackup(d *destination, compiled routing.Result) bool {
	if d.backupGraph == nil || d.backup == nil || d.row == nil {
		return false
	}
	if !levelsDiffer(d.backupGraph.get().FilterComplex, compiled.FilterComplex) {
		return true
	}
	if copyPathOf(d.row) {
		e.setLiveNote(d.row.ID, liveNote{applied: AppliedLive, reason: copyNoEffect})
		return true
	}
	e.mu.Lock()
	if noChildBehindDelay(d, d.backup) {
		d.backupGraph.set(compiled)
		e.mu.Unlock()
		return true
	}
	e.mu.Unlock()
	if err := liveApplyTo(d.backup, d.backupGraph, compiled); err != nil {
		e.setLiveNote(d.row.ID, liveNote{applied: AppliedRestart, reason: fallbackReason(err)})
		return false
	}
	e.setLiveNote(d.row.ID, liveNote{applied: AppliedLive})
	return true
}

// setLiveNote records a note. Takes e.mu; use setLiveNoteLocked under it.
func (e *Engine) setLiveNote(id int64, n liveNote) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.setLiveNoteLocked(id, n)
}

func (e *Engine) setLiveNoteLocked(id int64, n liveNote) {
	if e.liveNotes == nil {
		e.liveNotes = map[int64]liveNote{}
	}
	e.liveNotes[id] = n
	// The one sink every level-change outcome passes through, live or by
	// restart, so the stream is told exactly what the status line says.
	e.streamLevelLocked(id, n)
}

// DestinationLive returns what the most recent level change did to a
// destination: "live", or "restart" with the reason. ok is false when no level
// change has been recorded for it, which means its last change restarted it
// for a structural reason.
func (e *Engine) DestinationLive(id int64) (applied, reason string, ok bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	n, ok := e.liveNotes[id]
	return n.applied, n.reason, ok
}

// ForgetDestinationLive drops the recorded outcome for a destination, so the
// next reconcile's answer is the only one an API caller can see.
func (e *Engine) ForgetDestinationLive(id int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.liveNotes, id)
}

// levelChangeText is DestinationLive as the one line the status carries.
func (e *Engine) levelChangeText(id int64) string {
	applied, reason, ok := e.DestinationLive(id)
	switch {
	case !ok:
		return ""
	case applied == AppliedRestart:
		return "applied by restart: " + reason
	case reason != "":
		return "applied live: " + reason
	default:
		return "applied live"
	}
}

// DestinationRunning reports whether a destination currently has a process the
// live path could reach. The API uses it to tell "not running, stored for the
// next start" apart from a restart.
func (e *Engine) DestinationRunning(id int64) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	d := e.dests[id]
	return d != nil && d.proc != nil
}

// DestinationRun identifies the FFmpeg processes a destination is running on:
// its primary and, when it has one, its redundant feed. Two reads compare equal
// exactly when neither process was replaced in between, which is how a caller
// tells a reconcile that restarted a destination from one that left it running.
// A live level change keeps the process (the reconcile republishes the same one
// with the new graph); a restart, structural or a refused live change falling
// back, builds a new one. The zero value is a destination with no process.
//
// Only a STARTED process counts. A delayed destination's process is published
// while its buffer fills and started only when the first delayed packet is due
// (delayDue), and until then nothing is running to keep or restart.
type DestinationRun struct {
	primary, backup *supervisor.Process
}

// Running reports whether the read found a started primary process.
func (r DestinationRun) Running() bool { return r.primary != nil }

// DestinationRunOf reads which processes a destination is running on now.
func (e *Engine) DestinationRunOf(id int64) DestinationRun {
	e.mu.RLock()
	d := e.dests[id]
	var primary, backup *supervisor.Process
	if d != nil {
		primary, backup = d.proc, d.backup
	}
	e.mu.RUnlock()
	// Started takes the process's own lock, so it is asked outside e.mu.
	if primary == nil || !primary.Started() {
		return DestinationRun{}
	}
	if backup != nil && !backup.Started() {
		backup = nil
	}
	return DestinationRun{primary: primary, backup: backup}
}

// nothingToApply is said of a saved change that reaches nothing the destination
// runs from: a profile edit that compiles to the same command line, say music
// kept out of a mix the music track had already left.
const nothingToApply = "nothing this destination sends changed, so it kept running"

// What happened to the redundant feed when the primary output kept running.
// The answer is "live" then -- `applied` is about the output the audience
// watches -- and the reason says what the backup did.
const (
	backupRestarted = "the primary output kept running; its backup feed was restarted"
	backupStarted   = "the primary output kept running; its backup feed was started"
	backupStopped   = "the primary output kept running; its backup feed was stopped"
)

// AppliedSince is how a change took effect on a destination that was running
// on `before` when the change was saved, read once the reconcile that applied
// it has run: "live" when its primary process kept running (a level sent on the
// command channel, nothing to apply, or only the backup feed moved), "restart"
// when the primary was replaced. The reason is empty only for a level that went
// to the running process live; every other answer says why. Both empty when
// there is no honest answer: nothing was running before, or nothing is running
// now (the change stopped it), since a save that started or stopped a
// destination did neither.
//
// The processes decide before the level note does, so a note can never hide a
// replaced process. A caller must ForgetDestinationLive before the write, or a
// note from an earlier change is reported as this one's.
//
// HONEST LIMITATION, the same one LastReload states: this reads the engine as
// the reconcile left it, and a reconcile from elsewhere (a scheduler, an ingest
// event, a settings save) that lands in the same window is folded in. What it
// reports did happen to the destination; that this save alone caused it is
// not guaranteed.
//
// Read back, never predicted: E3 in the 2026-11-04 demo was a music-rights save
// on a destination whose music track had already left the mix. The engine kept
// the process, and the console, which only had its own guess, said it was
// restarting.
func (e *Engine) AppliedSince(id int64, before DestinationRun) (applied, reason string) {
	after := e.DestinationRunOf(id)
	if !before.Running() || !after.Running() {
		return "", ""
	}
	a, r, noted := e.DestinationLive(id)
	switch {
	case after.primary != before.primary:
		// A refused live level falls back to this restart; its note says why.
		if noted && a == AppliedRestart {
			return a, r
		}
		return AppliedRestart, structuralRestart
	case before.backup != nil && after.backup != nil && after.backup != before.backup:
		return AppliedLive, backupRestarted
	case before.backup == nil && after.backup != nil:
		return AppliedLive, backupStarted
	case before.backup != nil && after.backup == nil:
		return AppliedLive, backupStopped
	case noted:
		return a, r
	default:
		return AppliedLive, nothingToApply
	}
}
