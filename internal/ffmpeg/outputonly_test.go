package ffmpeg

import (
	"slices"
	"testing"
)

// Mutation: make DropOutputOnly keep the value after the flag. Observed to fail
// on "the flag and its value go, its neighbours stay in order".
func TestDropOutputOnlyTakesOutTheFlagAndItsValueOnly(t *testing.T) {
	for _, tt := range []struct {
		name          string
		argv          []string
		kept, dropped []string
	}{
		{
			name:    "the flag and its value go, its neighbours stay in order",
			argv:    []string{"-analyzeduration", "1000000", "-thread_queue_size", "1024", "-fflags", "+igndts"},
			kept:    []string{"-analyzeduration", "1000000", "-fflags", "+igndts"},
			dropped: []string{"-thread_queue_size", "1024"},
		},
		{
			name:    "alone, nothing is left",
			argv:    []string{"-thread_queue_size", "512"},
			kept:    nil,
			dropped: []string{"-thread_queue_size", "512"},
		},
		{
			name:    "a trailing flag with no value is dropped alone",
			argv:    []string{"-fflags", "+genpts", "-thread_queue_size"},
			kept:    []string{"-fflags", "+genpts"},
			dropped: []string{"-thread_queue_size"},
		},
		{
			name:    "every occurrence",
			argv:    []string{"-thread_queue_size", "8", "-re", "-thread_queue_size", "16"},
			kept:    []string{"-re"},
			dropped: []string{"-thread_queue_size", "8", "-thread_queue_size", "16"},
		},
		{
			name: "an argv without one is returned as it was",
			argv: []string{"-re", "-fflags", "+genpts"},
			kept: []string{"-re", "-fflags", "+genpts"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kept, dropped := DropOutputOnly(tt.argv)
			if !slices.Equal(kept, tt.kept) || (tt.kept == nil) != (kept == nil) {
				t.Errorf("kept = %q, want %q", kept, tt.kept)
			}
			if !slices.Equal(dropped, tt.dropped) {
				t.Errorf("dropped = %q, want %q", dropped, tt.dropped)
			}
		})
	}
}
