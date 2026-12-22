package keytest

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/keytest/fakertmp"
)

const key = "live_123456_SuperSecretValue"

func twitch(mutate func(*db.Destination)) *db.Destination {
	d := &db.Destination{Kind: db.DestRTMP, Platform: db.PlatformTwitch,
		URL: "rtmp://live.twitch.tv/app", StreamKey: key}
	if mutate != nil {
		mutate(d)
	}
	return d
}

func TestTargetAlwaysCarriesBandwidthTest(t *testing.T) {
	for _, c := range []struct{ url, key, want string }{
		{"rtmp://live.twitch.tv/app", key, "rtmp://live.twitch.tv/app/" + key + "?bandwidthtest=true"},
		{"rtmps://live.twitch.tv:443/app/", key, "rtmps://live.twitch.tv:443/app/" + key + "?bandwidthtest=true"},
		{"rtmp://sfo.contribute.live-video.net/app", key + "?bandwidthtest=true", "rtmp://sfo.contribute.live-video.net/app/" + key + "?bandwidthtest=true"},
		{"rtmp://ingest.global-contribute.live-video.net/app", key + "?bandwidthtest=false", "rtmp://ingest.global-contribute.live-video.net/app/" + key + "?bandwidthtest=true"},
	} {
		got, err := Target(twitch(func(d *db.Destination) { d.URL, d.StreamKey = c.url, c.key }))
		if err != nil || got != c.want {
			t.Errorf("Target(%s) = %q, %v; want %q", c.url, got, err, c.want)
		}
	}
}

func TestTargetRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		mutate func(*db.Destination)
		want   error
	}{
		"another platform": {func(d *db.Destination) { d.Platform = db.PlatformKick }, ErrNotTwitch},
		"not rtmp":         {func(d *db.Destination) { d.Kind = db.DestSRT }, ErrNotTwitch},
		"another host":     {func(d *db.Destination) { d.URL = "rtmp://relay.example.com/app" }, ErrNotTwitchServer},
		"lookalike host":   {func(d *db.Destination) { d.URL = "rtmp://eviltwitch.tv/app" }, ErrNotTwitchServer},
		"another IVS":      {func(d *db.Destination) { d.URL = "rtmps://abc.global-contribute.live-video.net/app" }, ErrNotTwitchServer},
		"not rtmp scheme":  {func(d *db.Destination) { d.URL = "https://live.twitch.tv/app" }, ErrNotTwitchServer},
		"query on the URL": {func(d *db.Destination) { d.URL = "rtmp://live.twitch.tv/app?a=1" }, ErrNotTwitchServer},
		"no key":           {func(d *db.Destination) { d.StreamKey = "" }, ErrNoKey},
		"unparseable":      {func(d *db.Destination) { d.StreamKey = key + "\x1b[1" }, ErrNoKey},
	} {
		got, err := Target(twitch(c.mutate))
		if !errors.Is(err, c.want) || got != "" {
			t.Errorf("%s: Target = %q, %v; want %v", name, got, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), key) {
			t.Errorf("%s: the error carries the key", name)
		}
	}
}

func ffmpegBin(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	return bin
}

func TestRunAgainstAFakeServer(t *testing.T) {
	bin := ffmpegBin(t)
	for _, c := range []struct {
		mode fakertmp.Mode
		want Verdict
	}{
		{fakertmp.Accept, Accepted},
		{fakertmp.Refuse, Rejected},
		{fakertmp.Drop, Rejected},
		{fakertmp.HangUp, Unreachable},
	} {
		t.Run(string(c.mode), func(t *testing.T) {
			srv := fakertmp.Start(t, c.mode)
			got, err := Run(context.Background(), bin, srv.URL+"/app/"+key+"?bandwidthtest=true")
			if err != nil || got != c.want {
				t.Fatalf("Run = %q, %v; want %q", got, err, c.want)
			}
			if c.mode == fakertmp.Accept {
				// The one that matters: without this parameter on the wire a
				// real test would put the channel live.
				if q := srv.Published(); !strings.Contains(q, "bandwidthtest=true") {
					t.Fatalf("the server received %q, without bandwidthtest=true", q)
				}
			}
		})
	}
}

func TestRunNothingListening(t *testing.T) {
	bin := ffmpegBin(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	got, err := Run(context.Background(), bin, "rtmp://"+addr+"/app/"+key)
	if err != nil || got != Unreachable {
		t.Fatalf("Run = %q, %v; want %q", got, err, Unreachable)
	}
}

func TestRunWithNoFFmpegSaysSoAndNothingElse(t *testing.T) {
	_, err := Run(context.Background(), "/nonexistent/ffmpeg", "rtmp://127.0.0.1:1/app/"+key)
	if !errors.Is(err, ErrNotRun) || strings.Contains(err.Error(), key) {
		t.Fatalf("err = %v; want ErrNotRun without the key", err)
	}
}

func TestRunIsKilledAtItsTimeout(t *testing.T) {
	bin := ffmpegBin(t)
	srv := fakertmp.Start(t, fakertmp.Silent)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	got, err := Run(ctx, bin, srv.URL+"/app/"+key)
	if err != nil || got != Unreachable {
		t.Fatalf("Run = %q, %v; want %q", got, err, Unreachable)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("Run took %v; the deadline did not kill FFmpeg", time.Since(start))
	}
}
