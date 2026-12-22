package chat

// Facebook Live comments over the Graph API.
//
// Facebook's live "chat" is the comment thread on the live video object, which
// means this adapter needs the live video id — and polyemesis already has it,
// because internal/oauth creates the broadcast and keeps Broadcast.ID (with
// oauth.FacebookLiveVideoID as the best-effort recovery from a stored stream
// key). Without one there is nothing to read, and that is a state this reports
// plainly rather than an error it raises: a Facebook destination whose key was
// pasted by hand has no id to find, and the operator should be told that in
// one sentence instead of watching an adapter fail in a loop.
//
// There is no long-poll or push option here, so this polls. Facebook publishes
// no per-endpoint quota to pace against the way YouTube does, so the interval
// is a constant with a backoff on error rather than a budget.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rainmanjam/polyemesis/internal/backoff"
	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/oauth"
	"github.com/rainmanjam/polyemesis/internal/platform"
)

const (
	// fbPollInterval is the comment poll spacing. Comments on a live video
	// arrive slower than Twitch chat and Facebook rate-limits per app rather
	// than per endpoint, so five seconds is responsive without being greedy.
	fbPollInterval = 5 * time.Second
	// fbMaxPollInterval is where the error backoff stops.
	fbMaxPollInterval = 2 * time.Minute
	// fbDefaultBackfill bounds what the first poll shows, for the same reason
	// YouTube's does: the thread already has history and replaying it as if it
	// were live is disorienting.
	fbDefaultBackfill = 5 * time.Minute
	// fbMaxRateWait bounds how long a rate-limit signal is honoured in one
	// sleep; Graph can ask for an hour, and the chat re-checks after this.
	fbMaxRateWait = 30 * time.Minute
	// fbJitter is the largest fraction subtracted from a backoff sleep, so
	// several accounts failing together do not retry in lockstep.
	fbJitter = 0.2
	// fbPageSize is how many comments one poll asks for.
	fbPageSize = 50
)

// FacebookConfig configures the comment poller.
type FacebookConfig struct {
	AccountRef string
	// Channel is the profile or Page name, for the tab header.
	Channel string
	Token   TokenFunc
	// LiveVideoID is the Graph id of the live video whose comments to read.
	// Empty is a supported, explained state — see Run.
	LiveVideoID string
	// Interval overrides the poll spacing.
	Interval time.Duration
	// PageAccess resolves the Page this account is connected as, with that
	// Page's access token. Blocking a person and running a poll on a Page's
	// live video both need it: the user token the chat is read with is refused
	// by the Page-only edges. Nil, or an error, means the account is a profile
	// (or the Page is no longer managed), and the actions that need a Page say
	// so instead of trying the user token.
	PageAccess func(ctx context.Context) (pageID, token string, err error)
	// ReactionsEnabled says whether the reaction tally is switched on in the
	// Activity settings. Nil is off, and an off tally makes no request.
	ReactionsEnabled func() bool

	APIBase string
	HTTP    *http.Client
	Now     func() time.Time
	Sleep   func(context.Context, time.Duration) bool
	// Rand returns a number in [0,1) for backoff jitter; nil uses math/rand.
	Rand func() float64
}

// FacebookAdapter reads the comments on one live video.
type FacebookAdapter struct {
	cfg FacebookConfig

	mu     sync.Mutex
	health Health
	// lastSeen is the newest comment timestamp delivered so far. Facebook
	// returns the thread newest-first with no cursor that survives a restart,
	// so this timestamp is what stops the same comments being redelivered every
	// poll. The times are whole seconds, so a comment at lastSeen itself may be
	// new: atLastSeen holds the ids already delivered in that second. The Hub's
	// dedupe is not relied on, as other platforms' traffic can push an id out.
	lastSeen   time.Time
	atLastSeen map[string]bool
	// pageID, pageTok and pageExpiry cache the resolved Page access.
	pageID, pageTok string
	pageExpiry      time.Time
	notPageUntil    time.Time
	// react is the reaction tally's state; see facebook_activity.go.
	react fbReactions
}

// NewFacebook builds the adapter.
func NewFacebook(cfg FacebookConfig) (*FacebookAdapter, error) {
	if cfg.Token == nil {
		return nil, fmt.Errorf("facebook chat is not configured: no access token, so connect the Facebook account in Settings → Platforms")
	}
	if cfg.APIBase == "" {
		cfg.APIBase = platform.GraphAPIRoot
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = backoff.SleepCtx
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Float64
	}
	if cfg.Interval <= 0 {
		cfg.Interval = fbPollInterval
	}
	return &FacebookAdapter{cfg: cfg, health: Health{State: StateConnecting}}, nil
}

func (f *FacebookAdapter) Platform() db.Platform { return db.PlatformFacebook }
func (f *FacebookAdapter) Account() string       { return f.cfg.AccountRef }

// Delete removes one comment from the live video's thread.
//
// Facebook's live chat IS the comment thread on the video, so moderating it is
// comment moderation: DELETE /{comment_id}. There is no chat-specific endpoint
// and no separate moderation surface to find.
//
// Facebook is the only one of the four platforms with a reversible option --
// `is_hidden` takes a comment off the public thread without destroying it -- and
// Hide below uses it. Delete is the irreversible one, kept separate rather than
// hidden behind a flag, because a moderator choosing between "hide" and "destroy"
// should have to say which.
func (f *FacebookAdapter) Delete(ctx context.Context, commentID string) error {
	commentID = strings.TrimSpace(commentID)
	if commentID == "" {
		return fmt.Errorf("no comment id to delete")
	}
	err := doJSON(ctx, f.cfg.HTTP, http.MethodDelete,
		f.cfg.APIBase+"/"+url.PathEscape(commentID), f.commentToken(ctx), nil, nil)
	if err != nil {
		return f.moderationError(err, "delete")
	}
	return nil
}

// Hide takes a comment off the public thread, or puts it back.
//
// The only reversible moderation primitive across all four platforms. Worth
// having explicitly: a comment hidden in error costs an apology, and a comment
// deleted in error costs the thing itself. Facebook keeps it visible to its
// author and their friends, which is the platform's decision and not something
// polyemesis can change -- so this is "off the public thread", not "gone".
func (f *FacebookAdapter) Hide(ctx context.Context, commentID string, hidden bool) error {
	commentID = strings.TrimSpace(commentID)
	if commentID == "" {
		return fmt.Errorf("no comment id to hide")
	}
	err := doJSON(ctx, f.cfg.HTTP, http.MethodPost,
		f.cfg.APIBase+"/"+url.PathEscape(commentID),
		f.commentToken(ctx), map[string]any{"is_hidden": hidden}, nil)
	if err != nil {
		verb := "hide"
		if !hidden {
			verb = "unhide"
		}
		return f.moderationError(err, verb)
	}
	return nil
}

// moderationError turns a Graph API refusal into the sentence that fixes it.
//
// The permission story here is the one that costs people a day. Reading comment
// ids on a Page post needs the MODERATE task permission under Page Public
// Content Access, so an app that can happily READ the thread can still be unable
// to act on it — and the error for that reads like a generic permissions
// failure.
func (f *FacebookAdapter) moderationError(err error, verb string) error {
	f.dropPageToken(err)
	if fbTokenDead(err) {
		return Fatal(fmt.Errorf("facebook rejected the access token; reconnect the Facebook account in Settings → Platforms"))
	}
	if fbNotFound(err) {
		return fmt.Errorf("Facebook no longer has that comment; it may already be gone: %w", err)
	}
	if wait, limited := fbRateLimited(err); limited {
		return fmt.Errorf("Facebook is rate-limiting polyemesis, so it could not %s that comment. %s", verb, fbWaitAdvice(wait))
	}
	switch statusOf(err) {
	case http.StatusForbidden:
		return fmt.Errorf("Facebook refused to %s that comment. Acting on a Page's comments needs the "+
			"MODERATE task permission on that Page, which is separate from being able to read them: %w", verb, err)
	}
	return err
}

func (f *FacebookAdapter) Health() Health {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.health
}

func (f *FacebookAdapter) setHealth(state State, detail string) {
	f.mu.Lock()
	f.health = Health{State: state, Detail: detail}
	f.mu.Unlock()
}

// SetLiveVideoID points the adapter at a broadcast. The go-live path calls it
// when it creates one, so an adapter attached before the broadcast existed
// starts working without being restarted.
func (f *FacebookAdapter) SetLiveVideoID(id string) {
	f.mu.Lock()
	f.cfg.LiveVideoID = strings.TrimSpace(id)
	f.mu.Unlock()
}

func (f *FacebookAdapter) liveVideoID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg.LiveVideoID
}

// Run polls the comment thread until ctx ends.
// pollStep runs one comment poll and says how long to wait before the next. stop
// says Run must return ret: a fatal error, or a poll that is finished for good.
func (f *FacebookAdapter) pollStep(ctx context.Context, id string, sink Receiver, interval *time.Duration) (pause time.Duration, stop bool, ret error) {
	_, err := f.poll(ctx, id, sink)
	if err != nil {
		done, fatal := f.classify(err)
		if fatal != nil {
			return 0, true, fatal
		}
		if done {
			return 0, true, nil
		}
		return f.backoffAfterError(err, interval), false, nil
	}
	*interval = f.cfg.Interval
	f.setHealth(StateLive, "")
	f.pollReactions(ctx, id, sink)
	return *interval, false, nil
}

// backoffAfterError doubles the poll interval (never past fbMaxPollInterval),
// reports the degraded state the error calls for, and returns the jittered
// pause before the next poll.
func (f *FacebookAdapter) backoffAfterError(err error, interval *time.Duration) time.Duration {
	// Back off on error, but never past the point where a recovered
	// API takes two minutes to be noticed.
	*interval = min(*interval*2, fbMaxPollInterval)
	pause := *interval - time.Duration(f.cfg.Rand()*fbJitter*float64(*interval))
	if wait, limited := fbRateLimited(err); limited {
		// A real rate-limit signal is a floor under the backoff.
		pause = max(pause, min(wait, fbMaxRateWait))
		f.setHealth(StateDegraded, fmt.Sprintf("Facebook is rate-limiting polyemesis; retrying in %s",
			pause.Round(time.Second)))
	} else if statusOf(err) == http.StatusForbidden {
		f.setHealth(StateDegraded, fbForbiddenDetail)
	} else if fbNotFound(err) {
		f.setHealth(StateDegraded, fbGoneOrNoAccessDetail)
	} else {
		f.setHealth(StateDegraded, "Facebook comments are not being read right now: "+fbSummary(err))
	}
	return pause
}

func (f *FacebookAdapter) Run(ctx context.Context, sink Receiver) error {
	f.mu.Lock()
	// Never moved backwards: a reconnect must not read delivered comments again.
	if start := f.cfg.Now().Add(-fbDefaultBackfill); start.After(f.lastSeen) {
		f.lastSeen, f.atLastSeen = start, nil
	}
	f.mu.Unlock()
	f.resetReactions()

	interval := f.cfg.Interval
	for ctx.Err() == nil {
		id := f.liveVideoID()
		if id == "" {
			// Not a failure. A Facebook destination whose key was pasted by
			// hand has no live video object polyemesis knows about, and saying
			// so once is worth more than an adapter that keeps restarting.
			f.setHealth(StateDegraded,
				"Facebook comments need the live video polyemesis created. This destination has no live video id, "+
					"which happens when the stream key was pasted by hand rather than fetched by connecting the account.")
			if !f.cfg.Sleep(ctx, fbMaxPollInterval) {
				return nil
			}
			continue
		}

		pause, stop, ret := f.pollStep(ctx, id, sink, &interval)
		if stop {
			return ret
		}

		if !f.cfg.Sleep(ctx, pause) {
			return nil
		}
	}
	return nil
}

// fbComment is one comment as Graph returns it.
type fbComment struct {
	ID   string `json:"id"`
	From struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"from"`
	Message     string `json:"message"`
	CreatedTime string `json:"created_time"`
}

// poll fetches the newest page and delivers what has not been seen.
func (f *FacebookAdapter) poll(ctx context.Context, videoID string, sink Receiver) (int, error) {
	// reverse_chronological gives the newest comments first, which is what a
	// live thread needs: paging forward through an hours-old conversation to
	// reach the present would spend the whole broadcast catching up.
	//
	// live_filter is left at no_filter deliberately. Facebook's "low quality"
	// filter hides comments, and a chat pane that silently omits someone is
	// worse than one that shows a message the operator would have skipped.
	endpoint := fmt.Sprintf("%s/%s/comments?fields=id,from,message,created_time&order=reverse_chronological&live_filter=no_filter&limit=%d",
		f.cfg.APIBase, url.PathEscape(videoID), fbPageSize)

	var out struct {
		Data []fbComment `json:"data"`
	}
	tok, usedPage := f.commentTokenSource(ctx)
	err := doJSON(ctx, f.cfg.HTTP, http.MethodGet, endpoint, tok, nil, &out)
	if err != nil && usedPage && fbTokenDead(err) {
		// The cached Page token alone may be the dead one (a Page role change,
		// a short-lived Page token) while the user token is fine. Forget it and
		// retry once with a freshly minted Page token, or the user token if one
		// cannot be minted. Only if that also fails is the account's login gone.
		f.dropPageToken(err)
		tok, _ = f.commentTokenSource(ctx)
		out.Data = nil
		err = doJSON(ctx, f.cfg.HTTP, http.MethodGet, endpoint, tok, nil, &out)
	}
	if err != nil {
		f.dropPageToken(err)
		return 0, err
	}

	f.mu.Lock()
	seenBefore, seenIDs := f.lastSeen, f.atLastSeen
	f.mu.Unlock()

	// newestIDs is the ids delivered in the newest second, for the next poll.
	newest, newestIDs := seenBefore, maps.Clone(seenIDs)
	if newestIDs == nil {
		newestIDs = map[string]bool{}
	}
	// Walked backwards so the oldest of the new comments is delivered first
	// and the pane reads in conversation order.
	delivered := 0
	for i := len(out.Data) - 1; i >= 0; i-- {
		c := out.Data[i]
		m, ok := f.messageFrom(c)
		if !ok || m.At.Before(seenBefore) || (m.At.Equal(seenBefore) && seenIDs[m.ID]) {
			continue
		}
		if m.At.After(newest) {
			newest = m.At
			clear(newestIDs)
		}
		if m.At.Equal(newest) {
			newestIDs[m.ID] = true
		}
		delivered++
		sink.Deliver(m)
	}

	f.mu.Lock()
	if !newest.Before(f.lastSeen) {
		f.lastSeen, f.atLastSeen = newest, newestIDs
	}
	f.mu.Unlock()
	return delivered, nil
}

func (f *FacebookAdapter) messageFrom(c fbComment) (Message, bool) {
	if strings.TrimSpace(c.Message) == "" {
		return Message{}, false
	}
	at, err := time.Parse("2006-01-02T15:04:05-0700", c.CreatedTime)
	if err != nil {
		// Graph has used both offset spellings over the years; RFC 3339 is the
		// other one, and a comment with an unreadable timestamp is still a
		// comment.
		if at, err = time.Parse(time.RFC3339, c.CreatedTime); err != nil {
			at = f.cfg.Now()
		}
	}
	return Message{
		ID:       c.ID,
		Platform: db.PlatformFacebook,
		Account:  f.cfg.AccountRef,
		Channel:  f.cfg.Channel,
		Text:     c.Message,
		At:       at,
		Author: Author{
			ID:   c.From.ID,
			Name: c.From.Name,
		},
	}, true
}

// classify decides what a Graph failure means. Anything unrecognised is
// transient by default: Graph's error taxonomy is large, and treating an
// unfamiliar code as terminal would end a working chat over something that
// would have cleared on the next poll.
func (f *FacebookAdapter) classify(err error) (done bool, fatal error) {
	switch {
	case fbTokenDead(err), errors.Is(err, oauth.ErrReconnectRequired):
		// Graph sends an expired or revoked token as HTTP 400 with code 190
		// (subcodes 458/459/460/463/464/467) as often as 401, so the status
		// alone is not enough. A refresh the platform refused for good
		// (ErrReconnectRequired from the token source) is the same state.
		f.setHealth(StateFailed, "Facebook rejected the access token; reconnect the Facebook account in Settings → Platforms")
		return false, Fatal(fmt.Errorf("facebook rejected the access token; reconnect the Facebook account in Settings → Platforms"))
	case statusOf(err) == http.StatusNotFound || statusOf(err) == http.StatusGone:
		// The live video is gone: the broadcast ended and Facebook has
		// finalised or removed the object.
		f.setHealth(StateStopped, "this Facebook live video has ended")
		return true, nil
	case fbNotFound(err):
		// 400 code 100 subcode 33. Graph's own text for it is "does not exist,
		// cannot be loaded due to missing permissions, or does not support this
		// operation", so it is NOT proof the broadcast ended: a lost permission
		// or the wrong token reads the same. Keep polling and say both.
		f.setHealth(StateDegraded, fbGoneOrNoAccessDetail)
		return false, nil
	case statusOf(err) == http.StatusForbidden:
		f.setHealth(StateDegraded, fbForbiddenDetail)
		return false, nil
	}
	return false, nil
}

// fbGoneOrNoAccessDetail is the health text for 400 code 100 subcode 33 on the
// comment thread, which Graph uses for a deleted object and a missing
// permission alike.
const fbGoneOrNoAccessDetail = "Facebook says this live video no longer exists, or this account lost access to it. " +
	"If the broadcast is still running, reconnect the Facebook account in Settings → Platforms."

// fbForbiddenDetail is the health text for a 403 on the comment thread.
const fbForbiddenDetail = "Facebook refused to return comments for this live video. Reading comments needs the same " +
	"permissions the broadcast was created with; if this is a Page, the connection needs " +
	"pages_read_engagement."

// fbWaitAdvice is the sentence appended to a rate-limit refusal.
func fbWaitAdvice(wait time.Duration) string {
	if wait > 0 {
		return fmt.Sprintf("Facebook asked for about %s before the next try.", wait.Round(time.Second))
	}
	return "Wait a few minutes and try again."
}
