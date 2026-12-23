package api

import (
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/config"
	"github.com/rainmanjam/polyemesis/internal/db/dbtest"
	"github.com/rainmanjam/polyemesis/internal/secrets"
)

// productionCostServer is testServer with the password hashed at the cost a
// real install uses. The cheap cost the other tests use is too quick to tell
// "hashed" from "did not hash".
func productionCostServer(t *testing.T) http.Handler {
	t.Helper()
	store := dbtest.Open(t)
	if _, err := store.CreateUser("admin", testPassword); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	box, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	return New(Options{Config: config.Config{}, DB: store, Secrets: box, Version: "test",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), UploadFreeBytes: ampleDisk}).Handler()
}

func timedLogin(t *testing.T, h http.Handler, addr, username string, want int) time.Duration {
	t.Helper()
	r := jsonRequest(t, http.MethodPost, "/api/v1/auth/login",
		map[string]string{"username": username, "password": "wrong"})
	r.RemoteAddr = addr
	start := time.Now()
	w := do(t, h, r)
	took := time.Since(start)
	if w.Code != want {
		t.Fatalf("login as %q: status = %d, want %d", username, w.Code, want)
	}
	return took
}

// A wrong username must cost the same password hash a wrong password does, or
// the response time says which one was wrong. A throttled request must cost
// neither.
func TestWrongUsernameCostsAPasswordHashAndAThrottledOneDoesNot(t *testing.T) {
	h := productionCostServer(t)

	// The fastest of several, so a busy machine inflating one sample does not
	// decide the result, and taken in turns, so a machine that changes speed
	// partway slows both. Each from its own address: no penalties in play.
	wrongPassword, wrongUsername := time.Hour, time.Hour
	for i := 0; i < 5; i++ {
		host := "." + strconv.Itoa(i+1) + ":1000"
		wrongPassword = min(wrongPassword, timedLogin(t, h, "198.51.1"+host, "admin", http.StatusUnauthorized))
		wrongUsername = min(wrongUsername, timedLogin(t, h, "198.51.2"+host, "nobody", http.StatusUnauthorized))
	}
	// A quarter, not a half: without the hash the answer takes a few percent
	// of this, and a shared CI machine can double a sample.
	if wrongUsername < wrongPassword/4 {
		t.Errorf("wrong username answered in %v, wrong password in %v: the username can be told apart", wrongUsername, wrongPassword)
	}

	const addr = "203.0.113.77:1000"
	for i := 0; i < 6; i++ {
		timedLogin(t, h, addr, "nobody", http.StatusUnauthorized)
	}
	took := time.Hour
	for i := 0; i < 3; i++ {
		took = min(took, timedLogin(t, h, addr, "nobody", http.StatusTooManyRequests))
	}
	if took > wrongPassword/2 {
		t.Errorf("throttled guess took %v against %v for a hashed one: it must cost no hash", took, wrongPassword)
	}
}
