package api

import "github.com/rainmanjam/polyemesis/internal/db"

// startUnlessStopped is one start of a paced walk that began at mark (see
// db.StopMark). It looks for a stop on both sides of the start: one that lands
// during it may have written "off" before the start wrote "on", so the start is
// taken back. Neither side waits for the other, because a stop must never queue.
func (s *Server) startUnlessStopped(row *db.Destination, mark uint64) bulkDestResult {
	skipped := bulkDestResult{
		ID: row.ID, Name: row.Name, Platform: row.Platform, Outcome: bulkSkipped,
		Message: "it was stopped while this start was still working through the list, so this start left it alone",
	}
	if s.store.StoppedSince(row.ID, mark) {
		return skipped
	}
	res := s.bulkOne(row, true)
	if !s.store.StoppedSince(row.ID, mark) {
		return res
	}
	if undo := s.bulkOne(row, false); undo.Outcome != bulkStopped {
		return undo
	}
	return skipped
}
