package db

import "sync"

// stopLog remembers when each destination was last told to stop, so a paced
// start still walking its list can see that a stop overtook it. In memory only:
// no walk outlives the process. The zero value is ready to use.
//
// STOP WINS. A paced start of four destinations takes six seconds or more, and
// a stop pressed in that time used to be undone: the walk carried on and
// started the destinations it had not reached, after the operator had been told
// they were stopped.
//
// It lives beside the flag because every stop arrives at that write: the API,
// stop-all, MCP, the OBS bridge, stop-on-ingest-loss and the scheduler.
type stopLog struct {
	mu   sync.Mutex
	seq  uint64
	last map[int64]uint64
}

// NoteStop records a stop of id. The writes below call it themselves; a caller
// needs it only for a stop that passes over a destination already off.
func (d *DB) NoteStop(id int64) {
	d.stops.mu.Lock()
	defer d.stops.mu.Unlock()
	if d.stops.last == nil {
		d.stops.last = map[int64]uint64{}
	}
	d.stops.seq++
	d.stops.last[id] = d.stops.seq
}

// StopMark is what a paced start takes before its first destination.
func (d *DB) StopMark() uint64 {
	d.stops.mu.Lock()
	defer d.stops.mu.Unlock()
	return d.stops.seq
}

// StoppedSince reports whether id was told to stop after mark was taken.
func (d *DB) StoppedSince(id int64, mark uint64) bool {
	d.stops.mu.Lock()
	defer d.stops.mu.Unlock()
	return d.stops.last[id] > mark
}
