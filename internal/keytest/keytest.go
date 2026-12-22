// Package keytest sends a few seconds of generated video to Twitch with its
// bandwidth-test parameter, to find out whether a stream key is accepted
// without going live.
//
// Twitch's own words (https://dev.twitch.tv/docs/video-broadcast/):
// "bandwidthtest=true" is "an optional query-string parameter that disables live
// viewing of the stream. It is used to verify bandwidth health on Twitch
// Inspector". Nothing else about it is documented, so nothing else is assumed.
//
// THE STREAM KEY IS IN THE URL, AND FFMPEG PRINTS THE URL when it fails. So
// none of FFmpeg's output ever leaves Run: not in the result, not in the error,
// and there is no log line here to carry it.
package keytest

import (
	"context"
	"errors"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/failreason"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/platform"
)

// Verdict is what one test found.
type Verdict string

// The three verdicts.
const (
	Accepted    Verdict = "accepted"
	Rejected    Verdict = "rejected"
	Unreachable Verdict = "could_not_connect"
)

const (
	// sendSeconds of video is enough for a refusal to arrive.
	sendSeconds = "5"
	// Timeout bounds the whole run; FFmpeg is killed at it.
	Timeout = 20 * time.Second
)

// Refusals. Fixed sentences: they are shown to the operator, so they must never
// quote the URL or the key.
var (
	ErrNotTwitch       = errors.New("only a Twitch destination can have its key tested")
	ErrNotTwitchServer = errors.New("this destination does not send to a Twitch ingest server, so a test there could go live")
	ErrNoKey           = errors.New("this destination has no usable stream key")
	ErrNotRun          = errors.New("the test could not be completed: FFmpeg failed")
)

// Target is the URL a test of d publishes to: where d itself would publish,
// with bandwidthtest=true.
//
// The host is checked because the parameter is Twitch's. Any other server
// ignores it, and a "test" sent there would be a broadcast.
func Target(d *db.Destination) (string, error) {
	if d.Platform != db.PlatformTwitch || d.Kind != db.DestRTMP {
		return "", ErrNotTwitch
	}
	u, err := url.Parse(d.URL)
	// err is dropped, not wrapped: url.Error quotes its input.
	if err != nil || (u.Scheme != "rtmp" && u.Scheme != "rtmps") || u.RawQuery != "" ||
		!twitchHost(u.Hostname()) {
		return "", ErrNotTwitchServer
	}
	if d.StreamKey == "" {
		return "", ErrNoKey
	}
	base, query, _ := strings.Cut(d.Target(), "?")
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", ErrNoKey
	}
	q.Set("bandwidthtest", "true")
	out := base + "?" + q.Encode()
	// Read back before anything is spawned: a key that hid the parameter (a
	// "#", say) would otherwise put the channel live.
	check, err := url.Parse(out)
	if err != nil || check.Query().Get("bandwidthtest") != "true" {
		return "", ErrNoKey
	}
	return out, nil
}

func twitchHost(h string) bool {
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return strings.HasSuffix(h, ".twitch.tv") ||
		strings.HasSuffix(h, ".contribute.live-video.net") ||
		// Enhanced Broadcasting's ingest. Exactly this name: other hosts under
		// the same suffix are other services' Amazon IVS channels.
		h == "ingest"+platform.IVSIngestHostSuffix
}

// Run publishes generated video to target and reports what happened. The child
// is killed when ctx ends or at Timeout, whichever is first. An error means the
// test reached no verdict; it carries nothing from FFmpeg.
func Run(ctx context.Context, ffmpegBin, target string) (Verdict, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	start := time.Now()
	out, err := ffmpeg.CombinedOutput(ctx, ffmpeg.Command{Name: ffmpegBin, Args: args(target)},
		ffmpeg.WithWaitDelay(time.Second))
	switch {
	case err == nil:
		return Accepted, nil
	case ctx.Err() != nil:
		return Unreachable, nil
	}
	var exited *exec.ExitError
	if !errors.As(err, &exited) {
		return "", ErrNotRun
	}
	return verdictFor(string(out), time.Since(start))
}

func verdictFor(output string, ran time.Duration) (Verdict, error) {
	lower := strings.ToLower(output)
	r, _ := failreason.Classify(failreason.Input{
		Stderr: strings.Split(output, "\n"), Failed: true, RanFor: ran,
	})
	switch {
	case r.Cause.Network():
		return Unreachable, nil
	// The server answered and said no. "Already publishing" is failreason's
	// PlatformNotReady, and it is an answer too.
	case r.Cause == failreason.KeyRejected || r.Cause == failreason.PlatformNotReady ||
		strings.Contains(lower, "server error:"):
		return Rejected, nil
	// The connection was open and publishing, and then was not: the far end
	// closed it.
	case strings.Contains(lower, "error muxing a packet") || strings.Contains(lower, "error writing trailer"):
		return Rejected, nil
	case strings.Contains(lower, "error opening output"):
		return Unreachable, nil
	}
	return "", ErrNotRun
}

// args is a small, cheap test picture and tone: 720p30 at about 2 Mbit/s.
func args(target string) []string {
	return []string{
		"-hide_banner", "-nostdin", "-nostats", "-loglevel", "error",
		// -re: send at real speed. Flat out, FFmpeg can finish before a
		// refusal arrives and exit as though the key had been accepted.
		"-re", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=30",
		"-re", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-b:v", "2000k", "-maxrate", "2000k", "-bufsize", "4000k", "-g", "60",
		"-c:a", "aac", "-b:a", "128k",
		"-t", sendSeconds,
		"-rw_timeout", "8000000",
		"-f", "flv", target,
	}
}
