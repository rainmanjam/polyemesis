package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rainmanjam/polyemesis/internal/config"
)

func attemptLogin(t *testing.T, h http.Handler, remoteAddr, forwardedFor, password string) int {
	t.Helper()
	r := jsonRequest(t, http.MethodPost, "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": password})
	r.RemoteAddr = remoteAddr
	if forwardedFor != "" {
		r.Header.Set("X-Forwarded-For", forwardedFor)
	}
	return do(t, h, r).Code
}

func TestRepeatedBadPasswordsEventuallyGet429WithRetryAfter(t *testing.T) {
	_, h, _ := testServer(t, config.Config{})

	const addr = "203.0.113.5:44444"
	for i := 0; i < 5; i++ {
		if code := attemptLogin(t, h, addr, "", "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401 while inside the free allowance", i+1, code)
		}
	}
	if code := attemptLogin(t, h, addr, "", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("attempt 6 status = %d, want 401", code)
	}

	r := jsonRequest(t, http.MethodPost, "/api/v1/auth/login",
		map[string]string{"username": "admin", "password": "wrong"})
	r.RemoteAddr = addr
	w := do(t, h, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 7 status = %d, want %d", w.Code, http.StatusTooManyRequests)
	}
	if got := w.Header().Get("Retry-After"); got == "" || got == "0" {
		t.Errorf("Retry-After = %q, want a positive number of seconds", got)
	}
}

func TestThrottledAddressIsRefusedEvenWithTheCorrectPassword(t *testing.T) {
	_, h, _ := testServer(t, config.Config{})

	const addr = "203.0.113.5:44444"
	for i := 0; i < 6; i++ {
		attemptLogin(t, h, addr, "", "wrong")
	}
	// The lockout has to bite before the password check, or an attacker still
	// gets an unlimited number of bcrypt comparisons out of us.
	if code := attemptLogin(t, h, addr, "", testPassword); code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want %d", code, http.StatusTooManyRequests)
	}
}

func TestThrottleIsPerAddressSoOneAttackerCannotLockEveryoneOut(t *testing.T) {
	_, h, _ := testServer(t, config.Config{})

	for i := 0; i < 20; i++ {
		attemptLogin(t, h, "198.51.100.1:5000", "", "wrong")
	}
	if code := attemptLogin(t, h, "203.0.113.5:44444", "", testPassword); code != http.StatusOK {
		t.Errorf("untouched address status = %d, want 200", code)
	}
}

func TestSuccessfulLoginResetsTheAddressBudget(t *testing.T) {
	_, h, _ := testServer(t, config.Config{})

	const addr = "203.0.113.5:44444"
	for i := 0; i < 5; i++ {
		attemptLogin(t, h, addr, "", "wrong")
	}
	if code := attemptLogin(t, h, addr, "", testPassword); code != http.StatusOK {
		t.Fatalf("login with the right password status = %d, want 200", code)
	}
	// Budget restored, so five more mistakes are still free.
	for i := 0; i < 5; i++ {
		if code := attemptLogin(t, h, addr, "", "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d after a success status = %d, want 401", i+1, code)
		}
	}
}

func TestForwardedForCannotDefeatTheThrottleUnlessProxiesAreTrusted(t *testing.T) {
	tests := []struct {
		name       string
		trustProxy bool
		peer       string
		want       int
	}{
		{
			name: "spoofed X-Forwarded-For is ignored, so the socket stays throttled",
			peer: "203.0.113.5:44444",
			want: http.StatusTooManyRequests,
		},
		{
			// The staging-readiness row 3 case. trustProxyHeaders is on, but
			// this client reached the listener directly -- the unit's --addr
			// :8080 overrides addr: 127.0.0.1 -- so its header is its own
			// bytes, not a proxy's, and must not buy it a fresh key.
			name:       "trust on, but a direct client's header is still ignored",
			trustProxy: true,
			peer:       "203.0.113.5:44444",
			want:       http.StatusTooManyRequests,
		},
		{
			name:       "through a proxy on loopback the header is the identity, so a new client starts fresh",
			trustProxy: true,
			peer:       "127.0.0.1:44444",
			want:       http.StatusUnauthorized,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, h, _ := testServer(t, config.Config{TrustProxyHeaders: tc.trustProxy})

			for i := 0; i < 6; i++ {
				attemptLogin(t, h, tc.peer, "10.0.0.1", "wrong")
			}
			if code := attemptLogin(t, h, tc.peer, "10.0.0.2", "wrong"); code != tc.want {
				t.Errorf("status = %d, want %d", code, tc.want)
			}
		})
	}
}

// A proxy in another container is not loopback; listing it is what makes its
// header believed.
func TestTrustedProxiesListsAProxyThatIsNotLoopback(t *testing.T) {
	_, h, _ := testServer(t, config.Config{TrustProxyHeaders: true, TrustedProxies: []string{"172.16.0.0/12"}})

	const bridge = "172.17.0.1:44444"
	for i := 0; i < 6; i++ {
		attemptLogin(t, h, bridge, "10.0.0.1", "wrong")
	}
	if code := attemptLogin(t, h, bridge, "10.0.0.2", "wrong"); code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401: a listed proxy's clients share one key", code)
	}
}

// A body that does not decode still passed Try, which spent a token from the
// budget every address shares. It must also count against the address that
// sent it, or one client can drain that budget with junk and never be slowed.
func TestMalformedLoginBodiesArePenalisedPerAddress(t *testing.T) {
	_, h, _ := testServer(t, config.Config{})

	send := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader("{not json"))
		r.RemoteAddr = "203.0.113.9:44444"
		r.Header.Set("Content-Type", "application/json")
		return do(t, h, r)
	}
	for i := 0; i < 6; i++ {
		if w := send(); w.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d status = %d, want 400", i+1, w.Code)
		}
	}
	w := send()
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 7 status = %d, want %d", w.Code, http.StatusTooManyRequests)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After on the throttled answer")
	}
}
