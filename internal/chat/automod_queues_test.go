package chat

// Model questions wait on a slow endpoint. Moderation actions must not.

import (
	"context"
	"fmt"
	"testing"

	"github.com/rainmanjam/polyemesis/internal/automod"
	"github.com/rainmanjam/polyemesis/internal/db"
)

// hideOrAsk hides a line reading "act" on the fast path and leaves every other
// line to the model.
type hideOrAsk struct{ *stubModerator }

func (hideOrAsk) CheckFast(_ db.Platform, s automod.Subject) automod.Verdict {
	if s.Text != "act" {
		return automod.Verdict{}
	}
	f := []automod.Finding{{Checker: automod.CheckerRules, Action: automod.ActionHideLocal}}
	return automod.Verdict{Findings: f, Act: f}
}

func TestAnActionDoesNotWaitForOrGetDroppedByTheModel(t *testing.T) {
	for name, questions := range map[string]int{
		"behind a model call in progress": 1,
		"behind a full model queue":       automodQueueDepth + 10,
	} {
		t.Run(name, func(t *testing.T) {
			h := testHub(t)
			release := make(chan struct{})
			defer close(release)
			mod := &stubModerator{modelOn: true, modelBlock: release}
			h.SetModerator(hideOrAsk{mod})

			sinks := make(chan Receiver, 1)
			attach(t, h, &fakeAdapter{
				platform: db.PlatformTwitch, account: "acct",
				runFn: func(ctx context.Context, sink Receiver) error {
					sinks <- sink
					<-ctx.Done()
					return nil
				},
			})
			sink := <-sinks

			sink.Deliver(Message{ID: "q0", Author: Author{ID: "u1"}, Text: "question"})
			waitFor(t, "the model call to start", func() bool {
				n, _ := mod.modelObserved()
				return n == 1
			})
			for i := 1; i < questions; i++ {
				sink.Deliver(Message{ID: fmt.Sprintf("q%d", i), Author: Author{ID: "u1"}, Text: "question"})
			}
			sink.Deliver(Message{ID: "bad", Author: Author{ID: "u2"}, Text: "act"})

			waitFor(t, "the action to be performed while the model is stuck", func() bool {
				for _, m := range h.History(DefaultHistory) {
					if m.ID == "bad" {
						return false
					}
				}
				return true
			})
		})
	}
}

// A verdict crosses from the model worker to the action worker.
func TestAnActionTheModelAsksForIsPerformed(t *testing.T) {
	h := testHub(t)
	f := []automod.Finding{{Checker: automod.CheckerModel, Action: automod.ActionHideLocal}}
	mod := &stubModerator{modelOn: true, modelVerdict: automod.Verdict{Findings: f, Act: f}}
	h.SetModerator(mod)
	attach(t, h, &fakeAdapter{
		platform: db.PlatformTwitch, account: "acct",
		messages: []Message{{ID: "bad", Author: Author{ID: "u1"}, Text: "question"}},
	})

	waitFor(t, "the model's action to be performed", func() bool {
		n, _ := mod.modelObserved()
		return n == 1 && len(h.History(10)) == 0
	})
}
