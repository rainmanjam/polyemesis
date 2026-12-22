package engine

import (
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/livevolume"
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

// delayedMixRow is a delayed destination with a mix, so its graph has a level
// that can be changed.
func delayedMixRow(t *testing.T, e *Engine) *db.Destination {
	t.Helper()
	row := testDestination(0, nil)
	row.Name, row.Profile, row.DelaySeconds = "delayed", mixProfile(0), 1
	row.SourceID = &e.sourceID
	saved, err := e.store.CreateDestination(row)
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	return saved
}

// mutedPlan is row's plan with its one track muted: a level-only change.
func mutedPlan(t *testing.T, e *Engine, row *db.Destination) destPlan {
	t.Helper()
	muted := *row
	muted.Profile = mixProfile(0)
	muted.Profile.Tracks[0].Muted = true
	return planFor(t, e, &muted)
}

// A level change on a delayed destination with no FFmpeg running has nothing to
// send a command to. It used to be torn down for it, losing everything held.
func TestALevelChangeWithNoFFmpegBehindTheDelayKeepsTheBuffer(t *testing.T) {
	for _, c := range []struct {
		name string
		// prepare brings the started destination to the state under test.
		prepare func(t *testing.T, e *Engine, d *destination)
		want    supervisor.State
	}{
		{"still filling", func(*testing.T, *Engine, *destination) {}, supervisor.StateStopped},
		{"between reconnects", func(t *testing.T, e *Engine, d *destination) {
			// The test engine has no FFmpeg binary, so the due start fails
			// and the process waits to reconnect.
			go feed(e.hub, 300)
			eventually(t, "the process to be between reconnects", 5*time.Second, func() bool {
				return d.proc.Status().State == supervisor.StateReconnecting
			})
		}, supervisor.StateReconnecting},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := storeEngine(t)
			row := delayedMixRow(t, e)
			if err := e.startDest(planFor(t, e, row), e.hub, 0); err != nil {
				t.Fatalf("startDest: %v", err)
			}
			t.Cleanup(func() { e.Stop() })
			d := destOf(e, row.ID)
			c.prepare(t, e, d)

			e.stopDestinations(map[int64]destPlan{row.ID: mutedPlan(t, e, row)})

			now := destOf(e, row.ID)
			if now == nil || now.delay != d.delay || now.proc != d.proc {
				t.Fatal("the destination was torn down for a level change, and its delay buffer with it")
			}
			if got := livevolume.Levels(now.graph.get().FilterComplex)["trk0"]; got != 0 {
				t.Errorf("the level for the next start is %v, want 0 (muted)", got)
			}
			if applied, reason, ok := e.DestinationLive(row.ID); !ok || applied != AppliedRestart || reason != storedForNextStart {
				t.Errorf("reported %q %q, want it stored for the next start", applied, reason)
			}
			if c.want == supervisor.StateStopped {
				// An upstream format event must not start it early to pick the
				// level up: it has not been started at all.
				e.respawnStaleLevels("test")
				time.Sleep(200 * time.Millisecond)
				if st := d.proc.Status().State; st != c.want {
					t.Errorf("the FFmpeg is %q before any delayed data exists", st)
				}
			}
		})
	}
}

// fakeFFmpegEngine is a store engine whose FFmpeg is this test binary, standing
// in for a child (see TestMain).
func fakeFFmpegEngine(t *testing.T) *Engine {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Every child stays up until it is stopped, unless a test says otherwise:
	// left alone the binary would refuse FFmpeg's flags and exit at once.
	t.Setenv(engineFakeChildCaptionTap, "hold")
	e, _ := storeEngine(t)
	e.tools.FFmpeg = self
	t.Cleanup(func() { e.Stop() })
	return e
}

// The re-probe is for a child that started before there was audio to look at.
// One still waiting for its delay has not started, and a held one was refused:
// restarting either does harm.
func TestTheReprobeLeavesAWaitingAndAHeldDestinationAlone(t *testing.T) {
	t.Run("filling its delay", func(t *testing.T) {
		e := fakeFFmpegEngine(t)
		row := delayedRow(t, e)
		if err := e.startDest(delayPlan(row), e.hub, 0); err != nil {
			t.Fatalf("startDest: %v", err)
		}
		d := destOf(e, row.ID)
		e.reprobeDestinationsThatNeverPublished("test")
		time.Sleep(300 * time.Millisecond)
		if st := d.proc.Status().State; st != supervisor.StateStopped {
			t.Fatalf("the FFmpeg is %q before any delayed data exists", st)
		}
	})

	t.Run("held", func(t *testing.T) {
		t.Setenv(engineFakeChildEchoLast, "[rtmp @ 0x1] Server error: authentication failed for ")
		e := fakeFFmpegEngine(t)
		row := testDestination(0, nil)
		row.SourceID = &e.sourceID
		row.Resilience = db.DestResilience{MinBackoffSeconds: 1, MaxBackoffSeconds: 1}
		row, err := e.store.CreateDestination(row)
		if err != nil {
			t.Fatalf("CreateDestination: %v", err)
		}
		if err := e.startDest(delayPlan(row), e.hub, 0); err != nil {
			t.Fatalf("startDest: %v", err)
		}
		d := destOf(e, row.ID)
		held := func() bool {
			st := d.proc.Status()
			return st.State == supervisor.StateFailed && st.Reason != nil && st.Reason.Held
		}
		eventually(t, "the destination to be held", 20*time.Second, held)
		e.reprobeDestinationsThatNeverPublished("test")
		time.Sleep(300 * time.Millisecond)
		if !held() {
			t.Fatalf("the re-probe lifted the hold: the process is %q", d.proc.Status().State)
		}
	})

	t.Run("running and never published is still restarted", func(t *testing.T) {
		e := fakeFFmpegEngine(t)
		row := testDestination(0, nil)
		row.SourceID = &e.sourceID
		row, err := e.store.CreateDestination(row)
		if err != nil {
			t.Fatalf("CreateDestination: %v", err)
		}
		if err := e.startDest(delayPlan(row), e.hub, 0); err != nil {
			t.Fatalf("startDest: %v", err)
		}
		d := destOf(e, row.ID)
		eventually(t, "the child to run", 10*time.Second, func() bool {
			return d.proc.Status().State == supervisor.StateRunning
		})
		time.Sleep(300 * time.Millisecond)
		before := d.proc.Status()
		if before.State != supervisor.StateRunning || before.Restarts != 0 {
			t.Fatalf("the child did not stay up: %q after %d restarts", before.State, before.Restarts)
		}
		pid := before.PID
		e.reprobeDestinationsThatNeverPublished("test")
		eventually(t, "a new child", 20*time.Second, func() bool {
			st := d.proc.Status()
			return st.State == supervisor.StateRunning && st.PID != pid
		})
	})
}

// A file destination writes to the recordings volume, so the free-space guard
// holds it as it holds the recorder. The volume is filled and freed through the
// guard itself, so onStorage is reached the way the sweep reaches it.
func TestTheFreeSpaceGuardHoldsFileDestinationsAndNothingElse(t *testing.T) {
	e := fakeFFmpegEngine(t)
	volume := func(bytes uint64) {
		e.recman.SetFreeSpace(func(string) (uint64, uint64, error) { return bytes, 1 << 40, nil })
		e.recman.CheckFreeSpace(e.currentRecordingSettings())
	}

	create := func(name string, kind db.DestKind, url string, delay int) *db.Destination {
		row := testDestination(0, nil)
		row.Name, row.Kind, row.URL, row.DelaySeconds = name, kind, url, delay
		row.Profile = mixProfile(0)
		row.SourceID = &e.sourceID
		if kind != db.DestRTMP {
			row.StreamKey = ""
		}
		saved, err := e.store.CreateDestination(row)
		if err != nil {
			t.Fatalf("CreateDestination: %v", err)
		}
		return saved
	}
	file := create("archive", db.DestFile, "archive.mkv", 0)
	audio := create("audio", db.DestAudio, "audio.m4a", 0)
	network := create("network", db.DestRTMP, "rtmp://ingest.example/app", 0)

	settings, err := e.effectiveSettings()
	if err != nil {
		t.Fatal(err)
	}
	if settings.Recording.MinFreeGB <= 0 {
		t.Fatalf("this test needs a free-space floor, got %v", settings.Recording.MinFreeGB)
	}
	setSettings(e, settings)
	e.mu.Lock()
	e.source, e.measured, e.probed = pairSource(), true, true
	e.measuredMode = settings.Ingest.Mode
	e.mu.Unlock()
	if err := e.Reconcile(); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	net := destOf(e, network.ID)
	if net == nil || net.proc == nil {
		t.Fatalf("the network destination did not start: %+v", statusFor(t, e, network.ID))
	}
	running := func(id int64) bool { d := destOf(e, id); return d != nil && d.proc != nil }
	if !running(file.ID) || !running(audio.ID) {
		t.Fatal("the file destinations did not start")
	}
	eventually(t, "the network destination to run", 10*time.Second, func() bool {
		return net.proc.Status().State == supervisor.StateRunning
	})
	pid := net.proc.Status().PID
	untouched := func() {
		t.Helper()
		d := destOf(e, network.ID)
		if d == nil || d.proc != net.proc || d.proc.Status().PID != pid {
			t.Fatal("the free-space guard restarted a network destination")
		}
	}

	// A delayed file destination that has been stopped is still writing its
	// tail to the volume.
	tail := create("tail", db.DestFile, "tail.mkv", 60)
	e.startDestinations(map[int64]destPlan{tail.ID: planFor(t, e, tail)})
	feed(destOf(e, tail.ID).hub, 100) // something for the tail to be made of
	tail.Enabled = false
	if _, err := e.store.UpdateDestination(tail); err != nil {
		t.Fatalf("UpdateDestination: %v", err)
	}
	if err := e.Reconcile(); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if drainingOf(e, tail.ID) == nil {
		t.Fatal("the delayed file destination is not playing out its tail")
	}
	lastReload := e.LastReload()

	fileProc := destOf(e, file.ID).proc
	volume(0)
	if drainingOf(e, tail.ID) != nil {
		t.Error("a delayed tail is still being written to a volume below the floor")
	}
	for _, row := range []*db.Destination{file, audio} {
		if running(row.ID) {
			t.Errorf("%s is still writing to a volume below the floor", row.Name)
		}
		if got := statusFor(t, e, row.ID).Error; got != heldForSpace {
			t.Errorf("%s says %q, want why it is held", row.Name, got)
		}
	}
	if st := fileProc.Status().State; st != supervisor.StateStopped {
		t.Errorf("the file destination's FFmpeg is %q", st)
	}
	untouched()

	volume(1 << 40)
	if !running(file.ID) || !running(audio.ID) {
		t.Error("the file destinations did not come back when space was freed")
	}
	// Nothing was saved, so nothing is reported as reloaded by a save.
	if got := e.LastReload(); !reflect.DeepEqual(got, lastReload) {
		t.Errorf("the guard replaced the last reload report with %+v", got)
	}
	untouched()
}
