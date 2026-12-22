package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/oauth"
)

// rotatingTokenEndpoint acts like a platform that rotates refresh tokens: the
// old one is spent the moment the request arrives, and the new one exists only
// in the response. It answers when release is closed.
type rotatingTokenEndpoint struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

// expiredTwitchAccount is a server whose one account needs a refresh, pointed
// at a rotating endpoint.
func expiredTwitchAccount(t *testing.T) (*Server, *db.DB, *db.PlatformAccount, *rotatingTokenEndpoint) {
	t.Helper()
	ep := &rotatingTokenEndpoint{entered: make(chan struct{}, 8), release: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ep.calls.Add(1)
		ep.entered <- struct{}{}
		select {
		case <-ep.release:
		case <-time.After(5 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)

	s, _, store, _ := engineServer(t, defaultTools(), Options{Providers: oauth.NewSet(oauth.WithBaseURL(srv.URL))})
	acct, err := store.UpsertPlatformAccount(s.box, &db.PlatformAccount{
		Platform: db.PlatformTwitch, AccountName: "ada", AccountRef: "ada-ref",
		AccessToken: "old-access", RefreshToken: "old-refresh",
		ExpiresAt: time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if err := store.PutPlatformCreds(s.box, db.PlatformTwitch, "cid", "secret"); err != nil {
		t.Fatalf("creds: %v", err)
	}
	return s, store, acct, ep
}

// Both places that spend a refresh token.
var refreshSites = map[string]func(*Server, context.Context, *db.PlatformAccount) error{
	"tokenFor": func(s *Server, ctx context.Context, a *db.PlatformAccount) error {
		_, err := s.tokenFor(ctx, a.ID)
		return err
	},
	"refreshNow": func(s *Server, ctx context.Context, a *db.PlatformAccount) error {
		_, err := s.refreshNow(ctx, a)
		return err
	},
}

// A browser that goes away mid-refresh must not take the rotated token with it:
// the old one is already spent, so losing the answer disconnects the account.
func TestACancelledCallerDoesNotLoseARotatedRefreshToken(t *testing.T) {
	for name, refresh := range refreshSites {
		t.Run(name, func(t *testing.T) {
			s, store, acct, ep := expiredTwitchAccount(t)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- refresh(s, ctx, acct) }()

			<-ep.entered
			cancel()
			// Give a cancellation that does reach the HTTP call time to abort it.
			time.Sleep(100 * time.Millisecond)
			close(ep.release)
			err := <-done

			got, gerr := store.GetPlatformAccount(s.box, acct.ID)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if got.RefreshToken != "new-refresh" {
				t.Fatalf("stored refresh token = %q, want the rotated one (refresh returned %v)", got.RefreshToken, err)
			}
		})
	}
}

// Detaching must not mean starting work for a caller that has already gone, as
// every background loop has once shutdown cancels its context.
func TestAnAlreadyCancelledCallerStartsNoRefresh(t *testing.T) {
	for name, refresh := range refreshSites {
		t.Run(name, func(t *testing.T) {
			s, _, acct, ep := expiredTwitchAccount(t)
			close(ep.release)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := refresh(s, ctx, acct); err == nil {
				t.Error("want an error for a cancelled caller")
			}
			if n := ep.calls.Load(); n != 0 {
				t.Errorf("the platform was called %d times, want 0", n)
			}
		})
	}
}

// The detached call still ends by itself, or a platform that never answers
// would hold the account's lock, and a shutdown waiting on the caller.
func TestADetachedRefreshHasItsOwnTimeout(t *testing.T) {
	defer func(d time.Duration) { tokenRefreshTimeout = d }(tokenRefreshTimeout)
	tokenRefreshTimeout = 200 * time.Millisecond

	for name, refresh := range refreshSites {
		t.Run(name, func(t *testing.T) {
			s, _, acct, ep := expiredTwitchAccount(t)
			defer close(ep.release)
			start := time.Now()
			if err := refresh(s, context.Background(), acct); err == nil {
				t.Error("want an error from a platform that never answers")
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("refresh took %v, want about %v", took, tokenRefreshTimeout)
			}
		})
	}
}
