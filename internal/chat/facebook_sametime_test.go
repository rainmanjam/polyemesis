package chat

// Facebook times comments to the whole second, so two comments can share the
// newest time and the second can appear only on a later poll.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFacebookCommentSharingTheNewestSecondIsDeliveredOnce(t *testing.T) {
	page := func(ids ...string) string {
		var c []string
		for _, id := range ids { // newest first, as Graph returns them
			c = append(c, fmt.Sprintf(`{"id":%q,"message":"hi","created_time":"2026-03-01T19:59:59+0000"}`, id))
		}
		return `{"data":[` + strings.Join(c, ",") + `]}`
	}
	var body atomic.Value
	body.Store(page("c1"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()
	a := fbAdapter(t, srv.URL, nil)

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	var got []string
	sink := SinkFunc(func(m Message) { got = append(got, m.ID) })
	// Run with a cancelled context does only its start-up, as a reconnect does.
	start := func() {
		if err := a.Run(stopped, sink); err != nil {
			t.Fatal(err)
		}
	}
	poll := func(want ...string) {
		t.Helper()
		got = nil
		if _, err := a.poll(context.Background(), "live-1", sink); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("delivered %v, want %v", got, want)
		}
	}

	start()
	poll("c1")
	body.Store(page("c2", "c1"))
	poll("c2")
	poll()
	start()
	poll()
}
