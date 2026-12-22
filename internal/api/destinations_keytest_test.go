package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/rainmanjam/polyemesis/internal/alerts"
	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/keytest/fakertmp"
)

const testedKey = "live_123456_SuperSecretValue"

type keyTestFixture struct {
	s     *Server
	h     http.Handler
	store *db.DB
	sign  func(*http.Request)
	logs  *lockedBuffer
	audit []alerts.Event
}

func newKeyTestFixture(t *testing.T) *keyTestFixture {
	t.Helper()
	f := &keyTestFixture{logs: &lockedBuffer{}}
	f.s, f.h, f.store, f.sign = engineServer(t, defaultTools(), Options{})
	// engineServer installs a discard logger, so it is swapped afterwards and
	// the handler rebuilt around it.
	f.s.log = slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.h = f.s.Handler()
	f.s.auditSink = func(ev alerts.Event) { f.audit = append(f.audit, ev) }
	return f
}

func (f *keyTestFixture) dest(t *testing.T, platform db.Platform, url string) *db.Destination {
	t.Helper()
	d, err := f.store.CreateDestination(&db.Destination{
		Name: "Twitch", Kind: db.DestRTMP, Platform: platform, URL: url, StreamKey: testedKey,
	})
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	return d
}

// against points the test at a fake. No request can do this.
func (f *keyTestFixture) against(t *testing.T, mode fakertmp.Mode) *fakertmp.Server {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	srv := fakertmp.Start(t, mode)
	f.s.keyTestFFmpeg = bin
	f.s.keyTestTarget = func(real string) string {
		_, rest, _ := strings.Cut(real, "://")
		_, path, _ := strings.Cut(rest, "/")
		return srv.URL + "/" + path
	}
	return srv
}

func (f *keyTestFixture) post(t *testing.T, id int64) *httptest.ResponseRecorder {
	t.Helper()
	r := jsonRequest(t, http.MethodPost, destinationPath(id, "/test-key"), nil)
	f.sign(r)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

// noKey fails if the stream key reached the response or a log line.
func (f *keyTestFixture) noKey(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for where, text := range map[string]string{"response": w.Body.String(), "log": f.logs.String()} {
		if strings.Contains(text, testedKey) || strings.Contains(text, "SuperSecret") {
			t.Errorf("the stream key is in the %s: %s", where, text)
		}
	}
}

func TestKeyTestReportsEachVerdictAndNeverTheKey(t *testing.T) {
	f := newKeyTestFixture(t)
	d := f.dest(t, db.PlatformTwitch, "rtmp://live.twitch.tv/app")
	for mode, want := range map[fakertmp.Mode]string{
		fakertmp.Accept: "accepted",
		fakertmp.Refuse: "rejected",
		fakertmp.Drop:   "rejected",
		fakertmp.HangUp: "could_not_connect",
	} {
		t.Run(string(mode), func(t *testing.T) {
			srv := f.against(t, mode)
			w := f.post(t, d.ID)
			var got map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got["result"] != want {
				t.Fatalf("status %d body %s; want result %q", w.Code, w.Body.String(), want)
			}
			if mode == fakertmp.Accept && !strings.HasSuffix(srv.Published(), testedKey+"?bandwidthtest=true") {
				t.Fatalf("published %q", strings.Replace(srv.Published(), testedKey, "<key>", 1))
			}
			// Without this the log half of noKey would be checking nothing.
			if !strings.Contains(f.logs.String(), "stream key test finished") {
				t.Fatalf("the log was not captured: %q", f.logs.String())
			}
			// A test raises no audit event, as starting a destination does not.
			if len(f.audit) != 0 {
				t.Fatalf("audit events: %+v", f.audit)
			}
			f.noKey(t, w)
		})
	}
}

func TestKeyTestRefusals(t *testing.T) {
	f := newKeyTestFixture(t)
	twitch := f.dest(t, db.PlatformTwitch, "rtmp://live.twitch.tv/app")
	f.s.keyTestTarget = func(string) string {
		t.Error("a refused test reached the point of publishing")
		return ""
	}
	for name, c := range map[string]struct {
		id     int64
		status int
	}{
		"another platform": {f.dest(t, db.PlatformKick, "rtmp://live.twitch.tv/app").ID, http.StatusBadRequest},
		"another server":   {f.dest(t, db.PlatformTwitch, "rtmp://relay.example.com/app").ID, http.StatusBadRequest},
		"no such row":      {99999, http.StatusNotFound},
	} {
		w := f.post(t, c.id)
		if w.Code != c.status {
			t.Errorf("%s: status %d, want %d (%s)", name, w.Code, c.status, w.Body.String())
		}
		f.noKey(t, w)
	}

	// Live: the destination itself, and another one holding the same key.
	other := f.dest(t, db.PlatformTwitch, "rtmp://live.twitch.tv/app")
	for name, live := range map[string]int64{"itself": twitch.ID, "same key elsewhere": other.ID} {
		f.s.destInUse = func(id int64) bool { return id == live }
		if w := f.post(t, twitch.ID); w.Code != http.StatusConflict {
			t.Errorf("live (%s): status %d, want 409 (%s)", name, w.Code, w.Body.String())
		}
	}
	f.s.destInUse = nil

	// One at a time.
	f.s.keyTesting.Lock()
	defer f.s.keyTesting.Unlock()
	if w := f.post(t, twitch.ID); w.Code != http.StatusConflict {
		t.Errorf("second test: status %d, want 409 (%s)", w.Code, w.Body.String())
	}
}

func TestKeyTestIsRefusedToAReadToken(t *testing.T) {
	f := newKeyTestFixture(t)
	d := f.dest(t, db.PlatformTwitch, "rtmp://live.twitch.tv/app")
	f.s.keyTestTarget = func(string) string { t.Error("publishing was reached"); return "" }
	raw := createScopedToken(t, f.h, f.sign, "reader", db.ScopeRead)
	r := jsonRequest(t, http.MethodPost, destinationPath(d.ID, "/test-key"), nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403 (%s)", w.Code, w.Body.String())
	}
}
