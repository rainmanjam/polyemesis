package engine

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/rainmanjam/polyemesis/internal/routing"
)

// Stored expert INPUT arguments carrying -thread_queue_size, which the console
// suggested in that field until #1137, start without it and with everything
// else they say. It did nothing before an -i on any FFmpeg polyemesis supports;
// FFmpeg 9.1 refuses it there (exit 234) and the destination never started.
//
// Each case compares the whole argv with a row that never stored the option,
// so a drop that also took a neighbour, or reordered one, fails too.
//
// Mutation: delete the `if field == "input"` block in expertArgv. Observed to
// fail every subtest but "the output side keeps it".
func TestStoredInputSideThreadQueueSizeIsDroppedAloneAtStart(t *testing.T) {
	compiled := routing.Result{FilterComplex: "anull", OutLabel: "a"}
	e := &Engine{log: testLogger()}
	argvFor := func(in, out string) []string {
		row := backupRow()
		row.ExtraInputArgs, row.ExtraOutputArgs = in, out
		return e.destArgs(row, compiled, "udp://127.0.0.1:1", row.Target())
	}
	for _, tt := range []struct {
		name, stored, want string
	}{
		{"alone, the row starts on its generated command", "-thread_queue_size 1024", ""},
		{"its neighbours run, in order", "-analyzeduration 1000000 -thread_queue_size 1024 -fflags +igndts", "-analyzeduration 1000000 -fflags +igndts"},
		{"a trailing flag with no value goes alone", "-fflags +igndts -thread_queue_size", "-fflags +igndts"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, want := argvFor(tt.stored, ""), argvFor(tt.want, ""); !equalArgs(got, want) {
				t.Errorf("stored input %q ran as\n  %q\nwant the same as %q:\n  %q", tt.stored, got, tt.want, want)
			}
		})
	}
	t.Run("the output side keeps it", func(t *testing.T) {
		got := argvFor("", "-thread_queue_size 64")
		lastInput := -1
		for i, a := range got {
			if a == "-i" {
				lastInput = i
			}
		}
		at := slices.Index(got, "-thread_queue_size")
		if at < 0 || at < lastInput || at+1 >= len(got) || got[at+1] != "64" {
			t.Errorf("output-side -thread_queue_size 64 is not after the last -i: %q", got)
		}
	})
}

// The drop is said once in the log, naming what went, so an operator reading
// why their argument is missing finds it. This Engine runs no goroutines, so
// the buffer holds only destArgs' own lines.
func TestDroppingAnInputSideOutputOnlyOptionIsLogged(t *testing.T) {
	var buf bytes.Buffer
	e := &Engine{log: slog.New(slog.NewTextHandler(&buf, nil))}
	row := backupRow()
	row.ExtraInputArgs = "-thread_queue_size 4096 -re"
	e.destArgs(row, routing.Result{FilterComplex: "anull", OutLabel: "a"}, "udp://127.0.0.1:1", row.Target())
	if !strings.Contains(buf.String(), "dropping expert input arguments") ||
		!strings.Contains(buf.String(), `dropped="-thread_queue_size 4096"`) {
		t.Errorf("no warning naming the dropped option; log:\n%s", buf.String())
	}
}
