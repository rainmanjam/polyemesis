package keytest

import (
	"os"
	"testing"
	"time"
)

// Real FFmpeg stderr, the fixtures failreason is pinned on, RTMPS included (the
// account-linked Twitch ingest is rtmps). The rule: a server that answered is
// never "could not connect".
func TestVerdictOnRealFFmpegOutput(t *testing.T) {
	for name, want := range map[string]Verdict{
		"rtmp-auth-failed":                          Rejected,
		"rtmp-onpublish-403":                        Rejected,
		"rtmp-already-publishing":                   Rejected,
		"rtmp-unknown-app":                          Rejected,
		"rtmp-flv1-dropped":                         Rejected,
		"ffmpeg9-rtmp-onpublish-403":                Rejected,
		"ffmpeg9-rtmps-refused-after-connect-close": Rejected,
		"ffmpeg9-rtmps-refused-after-connect-eof":   Rejected,
		"ffmpeg9-rtmps-refused-after-connect-reset": Rejected,
		"rtmp-connection-refused":                   Unreachable,
		"rtmp-dns-unresolvable":                     Unreachable,
		"rtmp-silent-ingest-timeout":                Unreachable,
		"rtmps-to-plain-port":                       Unreachable,
		"rtmps-untrusted-cert":                      Unreachable,
		"ffmpeg9-rtmp-connection-refused":           Unreachable,
		"ffmpeg9-rtmp-dns-unresolvable":             Unreachable,
		"ffmpeg9-rtmps-to-plain-port":               Unreachable,
	} {
		out, err := os.ReadFile("../failreason/testdata/" + name + ".stderr")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := verdictFor(string(out), time.Second); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
}
