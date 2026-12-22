package engine

import (
	"testing"

	"github.com/rainmanjam/polyemesis/internal/supervisor"
)

// A delayed destination that is still filling its buffer has a process that has
// not been started yet. It is in use all the same: a "no" here let a new
// Facebook live video be minted for it, and the buffer was lost to the restart.
func TestADestinationStillFillingItsDelayIsInUse(t *testing.T) {
	e, _ := storeEngine(t)
	row := delayedRow(t, e)
	if err := e.startDest(delayPlan(row), e.hub, 0); err != nil {
		t.Fatalf("startDest: %v", err)
	}
	t.Cleanup(func() { e.Stop() })
	if st := destOf(e, row.ID).proc.Status().State; st != supervisor.StateStopped {
		t.Fatalf("the FFmpeg is %q; this test needs it still waiting for the delay", st)
	}
	if !e.DestinationInUse(row.ID) {
		t.Fatal("a destination still filling its broadcast delay reads as free for a new start")
	}
}
