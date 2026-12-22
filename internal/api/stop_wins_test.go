package api

import (
	"context"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/obsbridge"
)

// The stop lands INSIDE a start: the start holds at its key-renewal lock, the
// stop writes "off" and returns, and only then does the start write "on".
func TestAStopDuringAStartTakesTheStartBack(t *testing.T) {
	o := obsServer(t)
	id := o.createDest(t, "Twitch")
	row, err := o.s.store.GetDestination(id)
	if err != nil {
		t.Fatal(err)
	}
	release := o.s.freshKey.lock(id)
	res := make(chan bulkDestResult, 1)
	mark := o.s.store.StopMark()
	go func() { res <- o.s.startUnlessStopped(row, mark) }()
	// Long enough for the start to reach the lock; the mark below proves it did.
	time.Sleep(100 * time.Millisecond)
	o.s.bulkOne(row, false)
	release()

	if got := <-res; got.Outcome != bulkSkipped {
		t.Errorf("outcome %q (%s), want skipped", got.Outcome, got.Message)
	}
	if o.enabled(t, id) {
		t.Error("the destination is on after its stop returned")
	}
	if got := o.s.store.StopMark(); got != mark+2 {
		t.Errorf("%d stops, want 2 (the operator's and the take-back): the stop did not land inside the start", got-mark)
	}
}

// The OBS bridge walks its own list, and its stop passes over a destination that
// is off already: a walk that has not reached that one yet must hear of it too.
func TestAStopHoldsForTheOBSWalkAndFromAStopThatSkips(t *testing.T) {
	o := obsServer(t)
	a, b := o.createDest(t, "Twitch"), o.createDest(t, "Kick")
	src := onlySourceID(t, o.h, o.sign)
	cfg := obsbridge.Config{SourceID: &src, Destinations: []int64{a, b}}
	acts := o.s.OBSActions()

	mark := o.s.store.StopMark()
	acts.Stop(context.Background(), cfg)
	if !o.s.store.StoppedSince(b, mark) {
		t.Error("an OBS stop of a destination that is still off is not remembered")
	}
	mark = o.s.store.StopMark()
	o.s.stopOneForIngestLoss(context.Background(), src, b)
	if !o.s.store.StoppedSince(b, mark) {
		t.Error("an ingest-loss stop of a destination that is still off is not remembered")
	}

	realPause := bulkPause
	t.Cleanup(func() { bulkPause = realPause })
	bulkPause = func(context.Context) bool {
		row, err := o.s.store.GetDestination(b)
		if err != nil {
			t.Fatal(err)
		}
		o.s.bulkOne(row, false)
		return true
	}
	out := acts.Start(context.Background(), cfg)
	if len(out) != 2 || out[1].Outcome != string(bulkSkipped) || o.enabled(t, b) {
		t.Errorf("the OBS start turned on a destination stopped before it was reached: %+v", out)
	}
}
