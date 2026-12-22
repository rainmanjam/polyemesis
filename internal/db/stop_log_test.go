package db

import "testing"

func TestEveryWriteThatTurnsADestinationOffIsAStop(t *testing.T) {
	d := testDB(t)
	mk := func(name string) *Destination {
		t.Helper()
		row, err := d.CreateDestination(&Destination{Name: name, Kind: "rtmp", Platform: PlatformCustom,
			URL: "rtmp://example.invalid/live", StreamKey: "k", Enabled: true, AudioBitrate: 160})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	a, b := mk("a"), mk("b")

	mark := d.StopMark()
	if err := d.SetDestinationEnabled(a.ID, false); err != nil {
		t.Fatal(err)
	}
	if !d.StoppedSince(a.ID, mark) {
		t.Error("turning it off is not a stop")
	}
	if d.StoppedSince(b.ID, mark) {
		t.Error("stopping one destination reads as stopping another")
	}
	if d.StoppedSince(a.ID, d.StopMark()) {
		t.Error("a start pressed after the stop is held off by it")
	}

	mark = d.StopMark()
	b.Enabled = false
	if _, err := d.UpdateDestination(b); err != nil {
		t.Fatal(err)
	}
	if !d.StoppedSince(b.ID, mark) {
		t.Error("saving a destination that was on as off is not a stop")
	}

	mark = d.StopMark()
	b.Name = "renamed"
	if _, err := d.UpdateDestination(b); err != nil {
		t.Fatal(err)
	}
	if d.StoppedSince(b.ID, mark) {
		t.Error("renaming a destination that is off holds a running start-all off it")
	}
	if err := d.SetDestinationEnabled(b.ID, true); err != nil {
		t.Fatal(err)
	}
	if d.StoppedSince(b.ID, mark) {
		t.Error("a start reads as a stop")
	}
}
