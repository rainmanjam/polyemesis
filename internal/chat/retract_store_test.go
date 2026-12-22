package chat

// A removed message must not end up in the stored scrollback, wherever the
// write of it has got to when the delete arrives.

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
)

// gatedStore is the real database with a door in front of the insert, so a
// delete can be made to arrive while a batch is being written.
type gatedStore struct {
	*db.DB
	entered chan struct{}
	release chan struct{}
}

func (g *gatedStore) AppendChatMessages(msgs []db.ChatMessage) (int, error) {
	g.entered <- struct{}{}
	<-g.release
	return g.DB.AppendChatMessages(msgs)
}

type retractingSink interface {
	Receiver
	Retract(messageID string)
	RetractUser(authorID string)
}

func openChatDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "chat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// deliverTwo attaches an adapter that delivers one message to be removed and one
// to be kept, and hands back its sink.
func deliverTwo(t *testing.T, h *Hub) retractingSink {
	t.Helper()
	sinks := make(chan retractingSink, 1)
	attach(t, h, &fakeAdapter{
		platform: db.PlatformTwitch, account: "acct",
		runFn: func(ctx context.Context, sink Receiver) error {
			sink.Deliver(Message{ID: "bad", Author: Author{ID: "u1", Name: "a"}, Text: "remove me"})
			sink.Deliver(Message{ID: "good", Author: Author{ID: "u2", Name: "b"}, Text: "keep me"})
			sinks <- sink.(retractingSink)
			<-ctx.Done()
			return nil
		},
	})
	return <-sinks
}

var removals = map[string]func(t *testing.T, h *Hub, s retractingSink){
	"platform delete": func(_ *testing.T, _ *Hub, s retractingSink) { s.Retract("bad") },
	"platform ban":    func(_ *testing.T, _ *Hub, s retractingSink) { s.RetractUser("u1") },
	"hide locally": func(t *testing.T, h *Hub, _ retractingSink) {
		if err := h.HideLocally(db.PlatformTwitch, "acct", "bad"); err != nil {
			t.Errorf("HideLocally: %v", err)
		}
	},
}

func wantOnlyGood(t *testing.T, d *db.DB) {
	t.Helper()
	rows, err := d.RecentChatMessages(10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.MessageID)
	}
	if len(ids) != 1 || ids[0] != "good" {
		t.Fatalf("stored messages = %v, want [good]", ids)
	}
}

func TestAMessageRemovedBeforeTheFlushIsNeverStored(t *testing.T) {
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			d := openChatDB(t)
			h := testHub(t, WithStore(d), WithFlush(time.Hour, 1000))
			sink := deliverTwo(t, h)
			remove(t, h, sink)
			h.Close() // the final flush
			wantOnlyGood(t, d)
		})
	}
}

func TestAMessageRemovedWhileItIsBeingWrittenDoesNotStayStored(t *testing.T) {
	for name, remove := range removals {
		t.Run(name, func(t *testing.T) {
			d := openChatDB(t)
			g := &gatedStore{DB: d, entered: make(chan struct{}, 8), release: make(chan struct{})}
			// A batch of two: the second delivery starts the flush.
			h := testHub(t, WithStore(g), WithFlush(time.Hour, 2))
			sink := deliverTwo(t, h)
			<-g.entered

			// The delete must not wait for the write: it runs on the adapter's
			// read loop, and a stalled database must not stall chat.
			done := make(chan struct{})
			go func() { defer close(done); remove(t, h, sink) }()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Error("the delete waited for the database write")
			}
			close(g.release)
			h.Close()
			wantOnlyGood(t, d)
		})
	}
}
