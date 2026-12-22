// Package engine is the orchestrator. It owns the relay hub and every
// supervised FFmpeg process, and keeps them reconciled against the database.
//
// The central idea is reconciliation, not commands: the API mutates rows and
// calls Reconcile, and the engine works out what must start, stop or restart.
// That is what makes "changing a routing profile restarts only that
// destination" fall out naturally instead of needing a special code path.
//
// Renditions are the same idea one level up: a shared video encode is a hub of
// its own with a supervised encoder feeding it, ref-counted by the enabled
// destinations that select it, and reconciled in dependency order so no
// destination is ever left reading a relay that has gone away.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rainmanjam/polyemesis/internal/alerts"
	"github.com/rainmanjam/polyemesis/internal/captions"
	"github.com/rainmanjam/polyemesis/internal/clips"
	"github.com/rainmanjam/polyemesis/internal/config"
	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/events"
	"github.com/rainmanjam/polyemesis/internal/eventstream"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/hooks"
	"github.com/rainmanjam/polyemesis/internal/meters"
	"github.com/rainmanjam/polyemesis/internal/multitrack"
	"github.com/rainmanjam/polyemesis/internal/playout"
	"github.com/rainmanjam/polyemesis/internal/procname"
	"github.com/rainmanjam/polyemesis/internal/recording"
	"github.com/rainmanjam/polyemesis/internal/relay"
	"github.com/rainmanjam/polyemesis/internal/routing"
	"github.com/rainmanjam/polyemesis/internal/scheduler"
	"github.com/rainmanjam/polyemesis/internal/stats"
	"github.com/rainmanjam/polyemesis/internal/supervisor"
	"github.com/rainmanjam/polyemesis/internal/transcribe"
)

// relayPortBase is where per-consumer loopback ports are allocated from.
const (
	relayPortBase = 21000
	relayPortSpan = 500
	// previewIdleDefault is how long the preview encoder outlives the last
	// playlist request when settings do not say.
	previewIdleDefault = 30 * time.Second
	// previewFlowGrace is how long after the last byte the preview still counts
	// its hub as live. Wider than previewSweep so an ordinary sampling gap
	// cannot read as a dead stream, and far narrower than previewIdleDefault
	// because a stream that ended should not hold an encoder for half a minute.
	previewFlowGrace = 10 * time.Second
	// previewSweep is how often idleness is re-evaluated. It is well under the
	// idle window so the stop lands near the deadline without a timer per
	// request.
	previewSweep = 5 * time.Second
	// previewStartDebounce keeps a burst of requests against a down encoder,
	// or a start that keeps failing, from turning into a burst of spawns.
	previewStartDebounce = 2 * time.Second
)

// stopTimeout bounds how long we wait for one child to exit.
//
// It is supervisor.ShutdownGrace plus a margin, because ShutdownGrace is the
// only thing that ends a child that does not heed the signal: a teardown that
// gives up first turns every unheeded stop into ErrStopDeadline and abandons
// a child the grace escalation would have reaped a moment later.
//
// EVERY TEARDOWN IN THIS PACKAGE WRITES `_ = proc.Stop(ctx)`, deliberately
// and with one exception. The teardowns below are all "this tier is going
// away": the port and the subscription are released whatever the answer, and
// there is no second thing to try, so ErrStopDeadline changes nothing they
// do. The exception is teardownDest, whose caller -- POST
// /destinations/{id}/stop -- reports the outcome to a human and therefore
// needs to know which of Stop's two arms ran (#209). The `_ =` is not a
// shrug: internal/testenv's TestEveryDiscardedStopSaysSo requires it, so
// that a discard nobody thought about looks different from these (#196).
//
// It is a package var rather than a const for one reason: a test that needs
// Stop's DEADLINE arm cannot afford to wait 12 real seconds for it, and 12s
// is not the property such a test is about. Nothing outside a test writes it.
var stopTimeout = supervisor.ShutdownGrace + stopMargin

// stopMargin is what stopTimeout allows beyond supervisor.ShutdownGrace.
const stopMargin = 4 * time.Second

// Engine owns the whole streaming pipeline.
//
// LOCK ORDER. A goroutine holding one of these mutexes may take only a mutex
// with a HIGHER number, never an equal or lower one. Locks on one row are
// never held together. The reasons for each lock are on its field; this is
// the one place the order between them is written down, and
// TestEngineLocksAreTakenInTableOrder reads this table and fails on a method
// that breaks it. -race cannot: an inversion is perfectly synchronised until
// the moment it deadlocks.
//
//	0  clipSetMu                -- SetClipBuffer, held across its store write and Reconcile
//	1  reconcileMu              -- held for the whole of a Reconcile
//	2  previewMu                -- preview lifecycle
//	3  selMu                    -- the selector tier
//	4  mu                       -- the engine's maps and children
//	5  stopMu, heldMu, sinkMu, levelRespawnMu, keyMu, healthMu, captPostMu -- leaves: take nothing while holding one
//
// previewMu before selMu is what StopWithin does, and nothing takes previewMu
// under selMu. Atomics and the locks inside other types (the hub, the
// supervisor, meters.Store) are outside this table. One of those is taken
// under mu on purpose: eventstream.Hub's, by streamLevelLocked. It is a leaf
// by construction -- Hub.Publish takes nothing else and calls nothing back --
// so holding mu across it orders nothing.
type Engine struct {
	// seiStages maps a destination id to its running SEI stage (captions_sei.go).
	// The caption sink looks stages up here from the CueRouter's timers.
	seiStages sync.Map
	// postQueues maps a destination id to its YouTube caption POST queue
	// (captions_post.go), looked up by the caption sink the same lock-free way.
	// captPosts is the owner's view of the same queues, under captPostMu, which is
	// a leaf: nothing else is taken while it is held. captionPosterFor builds a
	// poster from a URL; nil is the real YouTube poster, and tests replace it.
	postQueues       sync.Map
	captPostMu       sync.Mutex
	captPosts        map[int64]*destPoster
	captPostWarned   sync.Map
	captionPosterFor func(ingestURL string) captions.CaptionPoster

	// sourceID is the programme this engine owns. One engine per source: the
	// hub, the ingest, the recorder, the meters and the whole destination and
	// rendition map are all per-instance already, so running N of them is what
	// makes N programmes work rather than a rewrite of the reconciler.
	sourceID int64

	log   *slog.Logger
	cfg   config.Config
	store *db.DB
	tools *ffmpeg.Tools
	bus   *events.Broker
	hub   *relay.Hub
	alloc *relay.PortAllocator
	mon   *stats.Monitor
	// host is the process-wide resource sampler, owned and run by the manager.
	// READ ONLY from here: see New for why one engine must not sample the box
	// on behalf of the others. Nil on an engine built outside a manager.
	host   *stats.Host
	recman *recording.Manager
	// loudStore is the latest loudness report per destination. It carries its
	// own lock and is written from every analyser's stdout goroutine, so it is
	// deliberately outside e.mu.
	loudStore *meters.Store
	// play is the public HLS/DASH origin. It owns its own processes and
	// directory; the engine owns only the order it is reconciled in, which is
	// the part that matters — a variant reads a rendition hub, so it must come
	// up after that rendition and go down before it.
	play *playout.Manager

	// sink persists captured stderr beyond the in-memory ring. One sink for
	// every child on purpose: the file reads as a single interleaved timeline.
	// It is read on the stderr goroutine of every child and swapped whenever
	// the logging settings change, so it is atomic rather than under e.mu.
	sink atomic.Pointer[supervisor.FileSink]

	// meterInterval is the metering throttle, in nanoseconds.
	//
	// Atomic rather than under e.mu because it is read on the metering child's
	// stdout goroutine for every astats frame -- up to fifty a second -- and
	// taking the engine lock at that rate to answer a question that changes
	// once a month would be absurd. It exists at all because the value used to
	// be captured into the StdoutHandler closure at spawn time, which made
	// editing it a silent no-op.
	meterInterval atomic.Int64

	// feedGen numbers every source feed this engine has ever started, so the
	// seam ledger can name the outgoing and incoming feed of one switch without
	// ambiguity. Deliberately NOT a field on the selector: a tier that is torn
	// down and rebuilt would restart its own counter, and two feeds sharing a
	// number is precisely the confusion the ledger exists to remove when a run
	// is read back hours later. Atomic rather than under e.mu because it is
	// incremented inside startFeed, which already runs under selMu, and a second
	// lock ordering for a counter would be all cost.
	feedGen atomic.Uint64

	// reloadRec is the note collector for the reconcile currently in flight,
	// nil the rest of the time. Atomic because it is read from teardown paths
	// that hold e.mu.
	reloadRec  atomic.Pointer[reloadRecorder]
	lastReload atomic.Pointer[ReloadReport]
	sinkMu     sync.Mutex
	sinkCfg    db.LoggingSettings

	// stopMu guards unreaped.
	//
	// Its own lock and not e.mu: it is written from teardownDest, which already
	// runs under a reconcile, and read from Status(), which runs per WebSocket
	// push. Folding it into e.mu would put a per-push read behind a reconcile.
	stopMu sync.Mutex
	// unreaped records, per destination id, that the LAST stop of that
	// destination ended on Stop's DEADLINE arm rather than on its reap arm --
	// SIGKILL issued and not waited for, the child possibly still running.
	//
	// It exists because both arms set StateStopped, so the process state cannot
	// answer the one question a caller of POST /destinations/{id}/stop actually
	// has: may I reuse what it was holding? The supervisor already produces the
	// fact as ErrStopDeadline; before this, teardownDest threw it away one line
	// after it was computed and the API answered "stopped" either way (#209).
	//
	// Keyed by destination id and cleared when that destination next starts, so
	// it describes the current situation rather than accumulating history.
	unreaped map[int64]string
	// rolledOver records, per destination id, the path a file destination's
	// respawn was actually given when it differed from the configured one.
	//
	// Under stopMu with unreaped because it is the same KIND of state: a fact
	// about something that already happened, observed once, read back by Status
	// so an operator can be told. Neither belongs on the destination struct --
	// both outlive the process they describe.
	rolledOver map[int64]string
	// retiring holds destinations that have left e.dests but whose child has not
	// been confirmed dead, keyed by destination id and guarded by e.mu with it.
	//
	// IT EXISTS BECAUSE Status() COULD OTHERWISE REPORT A LIVE CHILD AS ABSENT.
	// stopDestinations deletes the entry, releases e.mu, and only then calls
	// teardownDest -- which does not ask the child to stop until much later. A
	// status read landing in that window found no destination and published a nil
	// Process for a destination that was delivering. Measured at 1 run in 6 on a
	// suite that reads status across a reconcile, where it reads as "the
	// destination died" (#462).
	//
	// A SEPARATE MAP RATHER THAN A FLAG ON destination, because the entry is gone
	// from e.dests by then -- that is the whole problem -- so there is nothing
	// left to carry a flag.
	retiring map[int64]*destination
	// draining holds stopped destinations whose broadcast delay is still
	// playing its tail out (#11), keyed by id and guarded by e.mu. Like
	// retiring, a separate map because the entry has left e.dests; unlike it,
	// for up to fifteen minutes, so Status, Stop now and shutdown all look here.
	draining map[int64]*destination
	// closing is what Stop is tearing down. Under mu. See writingFiles.
	closing []*destination
	// drains is install-wide when a Manager built this engine (it replaces
	// this engine's own before Start), so a start in ANY programme cuts a drain
	// of the same destination id in any other. Never two publishers on a key.
	drains *drainRegistry
	// cutRequested marks destinations whose next stop must CUT, not drain:
	// Stop now, stop-all and delete (CutOnStop). Guarded by e.mu, consumed by
	// the stopDestinations pass that follows.
	cutRequested map[int64]bool

	// reconcileMu serializes Reconcile end to end. It is NOT e.mu: e.mu is
	// dropped and retaken a dozen times inside one reconcile so that Status()
	// stays answerable while children are being spawned, which is exactly what
	// leaves two concurrent reconciles free to interleave.
	//
	// The hazard is not theoretical. startDestinations checks e.dests[id] ==
	// nil, unlocks, and only publishes at the end of startDest -- after
	// Allocate() and hub.Subscribe(). Two reconciles can both see nil, and
	// relay.Hub.SubscribeAddr is a bare map assignment on a deterministic name
	// (see destSubName), so the second REPLACES the first: the first FFmpeg
	// keeps running against a port the hub no longer sends to, its
	// *destination is overwritten in e.dests, and nothing will ever stop it or
	// release its port. The callers are genuinely concurrent -- five HTTP
	// handlers, the scheduler's actuator, and observeLoop.
	//
	// Taken OUTSIDE every other lock this file has, and it is the only one held
	// for the whole of a public method. Verified deadlock-free by the fact that
	// nothing holding e.mu, selMu or previewMu calls Reconcile: SwitchSource
	// holds selMu and does not, sweepPreview holds previewMu and does not, and
	// onCaptionsDegraded -- the one callback that does -- explicitly hands it
	// to a fresh goroutine rather than calling it inline.
	reconcileMu sync.Mutex

	// liveNotes records, per destination, what the last level change did:
	// applied live, or by a restart and why. Read by the API. Guarded by mu.
	liveNotes map[int64]liveNote
	// levelRespawning holds the processes respawnStaleLevels has already asked
	// to restart, so two upstream events in quick succession cycle a stale
	// destination once rather than twice. Its own mutex, not mu: it is written
	// from an ingest's state callback, which must never take mu for writing.
	levelRespawnMu  sync.Mutex
	levelRespawning map[*supervisor.Process]bool
	// restartCarry is, per destination, the process a refused live level change
	// tore down, so the start that replaces it can count that teardown as the
	// restart it is (supervisor.Process.InheritRestarts) instead of beginning
	// again at zero. Written by stopDestinations, consumed by startDest, and
	// cleared at the end of startDestinations for any destination that did not
	// start -- a count must not wait for a later, unrelated fresh start.
	// Guarded by mu.
	restartCarry map[int64]*supervisor.Process

	// heldMu guards heldPorts. Separate from e.mu because releasePort is called
	// from teardown paths that already hold it.
	heldMu sync.Mutex
	// heldPorts is every relay port this engine has taken and not given back.
	// See allocPort.
	heldPorts map[int]struct{}

	// reconciles counts completed Reconcile calls, for tests that need to prove
	// the work was ATTEMPTED rather than skipped.
	//
	// A field rather than a package var, for the reason passwordCost gives
	// above: a package-level seam is order-dependent under -count=N and cannot
	// run in parallel with anything else. Atomic because Reconcile is called
	// from several goroutines and a test reads it from another.
	reconciles atomic.Int64

	mu       sync.RWMutex
	ingest   *supervisor.Process
	recorder *supervisor.Process
	// recorderStopping counts recorder children taken out of the slot whose
	// Stop has not returned yet: still alive, still holding a segment open.
	// Under mu. See RecorderRunning.
	recorderStopping int
	preview          *supervisor.Process
	// previewHub is the hub the running preview subscribed to, kept so the stop
	// path unsubscribes from the one it actually joined and so a swap underneath
	// it can be noticed. Nil while no preview is running.
	previewHub *relay.Hub
	// previewRxBytes and previewRxAt track whether that hub has ADVANCED, which
	// is a different question from whether it has ever carried anything: a hub
	// that has gone quiet keeps its total, so a `RxBytes() > 0` test answers yes
	// for ever after the first byte.
	previewRxBytes uint64
	previewRxAt    time.Time
	// previewRxHub is the hub previewRxBytes was read from. A counter is only
	// comparable with itself: a DIFFERENT hub starts at zero, and comparing its
	// zero against the old hub's total reads as "the number changed", which is
	// the opposite of the truth.
	previewRxHub *relay.Hub
	meters       *supervisor.Process
	dests        map[int64]*destination
	rends        map[int64]*rendition
	// silence is the synthetic-audio tier, nil unless the ingest probed with
	// no audio at all. See silence.go.
	silence *silenceTier
	// sel is the source-selector tier, nil unless failover settings enable it.
	// It owns the one hub every downstream consumer subscribes to for its whole
	// life, which is what lets the source behind it change without restarting a
	// single destination.
	sel *selector
	// backup is the second listener, nil unless the tier is running one.
	backup *backupIngest
	// playlist is the file-playout tier, nil unless settings enable it. It is a
	// sibling of backup and not of the slate: both are a supervised process with
	// a hub of its own, running whether or not anybody is watching.
	playlist *playlistTier
	// heldSilenceSig freezes the silence tier's signature while the selector is
	// standing in for a departed primary. See holdSilence.
	heldSilenceSig string
	// loud is the EBU R128 analyser set, keyed by destination and mix. See reconcileLoudness: these are measurement processes and nothing
	// downstream depends on one, so they are reconciled last and their failure
	// costs a number on a dashboard rather than a stream.
	loud map[loudKey]*loudnessMon
	// loudOff is the operator's override of the analyser tier, pending a
	// settings field of its own. See SetLoudnessMonitor.
	loudOff bool
	// clip is the rolling capture buffer, nil unless it has been switched on.
	clipCap *clips.Capturer
	clipCfg clips.Config
	clipOn  bool
	// clipSetMu serialises SetClipBuffer, which stores the switch before it
	// applies it and must not interleave with itself (app-council A14).
	clipSetMu sync.Mutex
	clipSig   string
	clipPort  int
	// clipHub is which relay the buffer subscribed to, held for the same
	// reason metersHub is: an orphaned subscription forwards to a port the
	// allocator has since handed to somebody else.
	clipHub *relay.Hub

	// capt is the realtime captioner, nil unless it has been switched on.
	//
	// It is the one consumer in this file that deliberately competes with the
	// destination encoders for CPU instead of yielding to them, which is why it
	// is off by default, why it runs under the governor's nice wrapper, and why
	// it switches ITSELF off the moment it cannot keep up. See
	// internal/transcribe/live.go, and reconcileCaptions below.
	capt     *transcribe.LiveCaptioner
	captOn   bool
	captCfg  transcribe.LiveConfig
	captSig  string
	captPort int
	captHub  *relay.Hub
	captVTT  *transcribe.LiveVTT
	// captRoute fans the captioner's cues out to the captioned destinations, each
	// behind its own broadcast delay (#11). It lives and dies with the captioner.
	captRoute *captions.CueRouter
	// captDesired is the signature of the last configuration the destinations
	// asked for. The captioner's switch follows the destinations only when this
	// changes, so a degrade that switched it off stays off until the operator
	// saves something (the health guard is not overridden by a reconcile).
	captDesired string
	// captTargets are the captioned destinations and their delays, as the last
	// reconcile decided them. A route started later begins with this set.
	captTargets []captions.CueTarget
	// captPolicy is the programme's caption text policy, read on every cue by
	// the running fanout. Atomic because the captioner's goroutine reads it
	// while a reconcile writes it.
	captPolicy atomic.Pointer[captions.TextPolicy]
	// captLog is the running captioner's live cue log, closed with it.
	captLog *captions.CueLog
	// captBurn writes the running captioner's burn file; closing it blanks it.
	captBurn *captions.BurnWriter
	// captWarn is why captioning stopped, kept after the captioner is gone so
	// the operator finds out. A caption stream that vanishes silently is the
	// failure mode this whole feature is designed against.
	captWarn string
	// captBudget counts the captioner's quick self-exits in a row, so a tap that
	// dies right after every start is switched off rather than respawned on
	// every reconcile. See captionRestartBudget.
	captBudget captionRestartBudget
	// captAutoModel is the model the installed captioner picked for a blank
	// operator model, or "". See resolveCaptionConfig.
	captAutoModel string
	// captWake asks for a reconcile after the captioner's loop ends on its own.
	// Nil is the production behaviour, a Reconcile on its own goroutine; a test
	// on a partly built engine replaces it.
	captWake func()

	// whisper is the detected whisper.cpp, nil on an install without it, and
	// whisperDir where its models live. Both are set once by SetTranscriber.
	whisper     *transcribe.Tools
	whisperDir  string
	whisperNice func(name string, args []string) (string, []string)

	// alerter delivers webhooks and alertWatch decides what is worth
	// delivering. Both are outside e.mu: the watcher is touched only by
	// alertLoop, and the notifier is explicitly non-blocking, which is the
	// whole reason a slow endpoint cannot reach the reconcile loop.
	alerter *alerts.Notifier
	// alertAttempts is the delivery budget the manager pushed in, kept under
	// e.mu so AlertRetry can answer it. The notifier holds the authoritative
	// copy; this one exists because that copy is unexported and in another
	// package, which left no way to see that the push ever landed. Zero means
	// the operator never chose one. See SetAlertRetry.
	alertAttempts int
	// hooks delivers lifecycle webhooks and hookWatch derives their edges.
	//
	// The dispatcher is SHARED across every engine -- it is handed in by the
	// manager, not built here -- because a sequence number, a delivery log and
	// a retry queue all belong to the endpoint, and an endpoint is subscribed
	// to by the whole install rather than by one programme. The watcher is
	// per engine, because "has this source been publishing" is per source.
	//
	// Both may be nil on an Engine assembled field by field, which is how the
	// tests build one; every use is nil-safe.
	hooks     *hooks.Dispatcher
	hookWatch *hooks.Watcher
	// stream is the real-time events API's hub, shared across engines like
	// hooks and for the same reason; streamWatch is the per-programme half
	// that turns each sweep's webhook edges into stream events. Under e.mu
	// (stream) and owned by observeLoop (streamWatch). Both nil on an engine
	// assembled field by field; every use is nil-safe. See stream.go.
	stream      *eventstream.Hub
	streamWatch *eventstream.Watcher
	// ingestLoss is the stop-on-ingest-loss fallback's handler (under e.mu),
	// lossW its clock (owned by observeLoop) and lossDests a test's way to say
	// what is on air. See autostop.go.
	ingestLoss IngestLossHandler
	lossW      lossWatch
	lossDests  func() []DestStatus
	// sweepStatus is a test's way to see how often one sweep takes a status
	// snapshot; nil means Status.
	sweepStatus func() Status
	// statusCalls counts Status snapshots, so a test can say a sweep took one.
	statusCalls atomic.Int64
	// lossLive is whether the ingest (primary or backup) was arriving at the
	// last observe sweep, for the host's run-time re-check of a queued stop.
	lossLive atomic.Bool
	// lossRx is the hub byte counter as of the last observe sweep, so the
	// re-check can tell bytes that arrived since the sweep from none.
	lossRx atomic.Uint64
	// lifecycle is the THIRD consumer of the edges hookWatch derives, and it is
	// a consumer rather than a second sampler on purpose -- see observeLoop.
	// It decides when a platform's broadcast goes live and when it ends.
	//
	// An interface rather than a concrete type because the implementation lives
	// in internal/api, which imports this package. Nil on an engine assembled
	// field by field, which is how the tests build one; every use is nil-safe.
	lifecycle LifecycleObserver
	// keyChecker answers "has the platform rotated this destination's key?"
	// for a destination whose publish was refused. Under e.mu; nil means no
	// cross-check, which is what an engine built field by field has. The
	// answers are cached in keyChecks, under keyMu. See failreason.go.
	keyChecker KeyChecker
	keyMu      sync.Mutex
	keyChecks  map[int64]*keyCheckState
	// accountHealthReader and platformHealthChecker feed DestStatus's
	// AccountHealth and PlatformHealth. Both set by the manager, both nil-safe;
	// the platform readings are cached in healthChecks, under healthMu. See
	// destsignals.go.
	accountHealthReader   AccountHealthReader
	platformHealthChecker PlatformHealthChecker
	healthMu              sync.Mutex
	healthChecks          map[int64]*healthCheckState
	alertWatch            *alerts.Watcher
	// alertGate is SHARED across every engine, like hooks, and handed in by
	// the manager: it is what lets one engine speak for the install on the
	// recording volume, which every engine measures. Under e.mu; nil on an
	// engine assembled field by field, which admits everything.
	alertGate *alerts.InstallGate
	// facebookCaptions is the operator's provisional Facebook caption switch,
	// handed in by the manager from the startup environment. Off unless set.
	facebookCaptions atomic.Bool
	// sched flips destinations' enabled flags on a timetable, through the same
	// path a human uses.

	// playProcs mirrors the manager's running variants so the monitoring page
	// can list them beside every other child. The manager hands out its
	// processes as an opaque Runner, so this is the only place that still knows
	// they are supervisor.Processes.
	playProcs map[string]*supervisor.Process

	// *Sig fields hash the inputs that would require restarting the
	// corresponding process. Comparing them is what keeps an unrelated
	// settings change from cycling a healthy pipeline.
	ingestSig    string
	recorderSig  string
	previewSig   string
	metersSig    string
	recorderPort int
	previewPort  int
	metersPort   int
	// metersHub is which relay the sidecar subscribed to — the ingest's, or the
	// silence tier's. Held so it is unsubscribed from the same one, because an
	// orphaned subscription forwards to a port the allocator has since handed
	// to somebody else.
	metersHub *relay.Hub

	// sourceState is the ingest layout and the flags that say what it is.
	// Embedded, so every existing e.source / e.measured / e.probed still reads
	// the same -- see sourcestate.go for the invariant that ties them together
	// and for the five bugs that came from confusing two of them.
	sourceState
	// sourceName is the operator's label for this programme, refreshed on every
	// reconcile. Cached rather than read on demand: Status() runs per WebSocket
	// push and per telemetry tick, and a database read on that path buys
	// nothing -- a rename cannot happen without a reconcile.
	sourceName string
	// sourceToken is this programme's publish secret, refreshed on the same
	// reconcile as sourceName.
	//
	// It is here because it is not just a credential any more, it is an ADDRESS:
	// the RTMP ingest child dials rtmp://127.0.0.1:PORT/live/<token> to
	// subscribe to what the encoder published, so building that command needs
	// the token in hand. db.Settings carries the ingest block but not the token,
	// and reaching for the row inside ingestSpec would put a database read in
	// the middle of command construction for no benefit -- a rotation cannot
	// happen without a reconcile either.
	sourceToken string
	// sourceDisabled mirrors the source row's Enabled, inverted so the zero
	// value (before the first reconcile, or a row that will not read) is the
	// enabled reading the engine has always assumed. The shared SRT listener
	// refuses a disabled source's encoder, so a disabled SRT programme has no
	// ingest that could be lost; see ingestConfigured. Set where sourceName is,
	// for the same reason: enabling or disabling a source goes through a
	// reconcile.
	sourceDisabled bool
	// probeFailed is set while probes are failing, so the warning is logged on
	// the transition rather than on every 3s retry.
	probeFailed atomic.Bool
	// probeFails counts CONSECUTIVE probe failures, so a layout that cannot be
	// measured can be told apart from one that has merely not been measured
	// yet. See probeUnmeasurable and the hold in reconcileOutputs.
	probeFails atomic.Int64
	// destHold is why every destination is currently unplanned, or "" when they
	// are being planned normally. Written by reconcileOutputs from the holdDests
	// decision, read by Status.
	//
	// Atomic rather than under e.mu for the same reason probeFails is: the
	// decision is made in the middle of reconcileOutputs, which takes and drops
	// e.mu around the pieces it needs, and reaching for the write lock there to
	// publish one string would put this on the inside of a lock ordering it has
	// no business being part of. Nothing reads it together with another field.
	destHold atomic.Value // *HoldStatus, nil when nothing is held
	// holdSince is when the CURRENT hold began, unix nanos, 0 when nothing is
	// held. Atomic for the same reason probeFails is: read from the probe loop
	// and written from reconcile.
	holdSince atomic.Int64
	// streamSeen is whether the relay has carried bytes since the ingest last
	// started, set by probeLoop and cleared wherever the layout is invalidated.
	// The hold's ceiling only runs while it is true: see reconcileOutputs.
	streamSeen atomic.Bool
	// slateSeen is that streamSeen was set by the slate alone, with no ingest
	// delivering yet. Cleared with streamSeen, and when an ingest delivers.
	slateSeen atomic.Bool

	levels   ffmpeg.Levels
	levelsAt time.Time
	settings db.Settings

	// mtClient negotiates Twitch Enhanced Broadcasting. Nil is the production
	// value and means multitrack.Client's zero value, which talks to the real
	// endpoint. It is a field solely so a test can point the negotiation at an
	// httptest server through multitrack.Client.BaseURL -- the one seam that
	// package has, and one nothing at runtime writes.
	//
	// NOT UNDER e.mu and not atomic: it is written once, before the engine is
	// started, by a test in this package, and read on the reconcile goroutine.
	mtClient *multitrack.Client

	// previewMu serializes preview lifecycle changes. Unlike every other
	// child, the preview is started from an HTTP handler, so two playlist
	// requests can race to spawn it.
	previewMu sync.Mutex
	// selMu serializes every change to the selector tier, because the failover
	// sweep, a reconcile and an operator's manual switch can all reach it at
	// once. Always taken BEFORE e.mu, never the other way round.
	selMu sync.Mutex
	// selPanicMsg, selPanicAt and selPanicRelog remember and bound the last
	// selector decision panic this engine logged, so a persistent one -- e.g.
	// a map entry a future change forgot, hit on every sweep until an
	// operator or a deploy fixes it -- costs one stack walk and one full log
	// line, not two of each every second. Read and written only from
	// decideSource, which every caller (both reconcileSelector windows,
	// SwitchSource, and the sweep) reaches with selMu already held, so none
	// of the three fields needs a lock of its own.
	selPanicMsg string
	selPanicAt  time.Time
	// selPanicRelog is the window; its zero value means selPanicRelogDefault
	// (see decideSource), so a production Engine -- which never sets this
	// field -- gets exactly that window without any constructor having to
	// initialise it.
	selPanicRelog time.Duration
	// decideFn is a test seam that substitutes decideSource's call to
	// chooseSource. Nil -- always true in production -- means "use the real
	// chooseSource", so leaving it unset is what keeps decideSource's
	// behaviour unchanged: this field only ever matters to a test that sets
	// it.
	//
	// decideFn and selPanicRelog are fields on Engine, not package-level
	// vars, because a package-level var is shared by every Engine that
	// exists in the test binary, not just the one under test: a leaked
	// selectorLoop goroutine from an unrelated engine built with New() (see
	// manager_test.go, which starts one on every engine whether or not
	// failover is enabled) would read a package-level var concurrently with
	// a test in this package writing it -- a real `go test -race` failure,
	// and one that would only start firing once a production panic became
	// reachable, which is exactly what the planned fourth candidate kind
	// risks.
	//
	// What actually makes setting these two fields safe in this package's
	// tests is narrower than "before the engine is used": it is that those
	// tests build their engine directly as &Engine{...} (see failoverEngine
	// and TestSlateSpecFollowsTheProbedIngestRatherThanAForm) rather than
	// through New(), so no selectorLoop -- or any other goroutine of this
	// particular engine's -- ever exists to read either field concurrently.
	// Setting decideFn only after reconcileSelector has already built the
	// tier, as TestSwitchSourceRollsBackPinOnARecoveredPanic does, is still
	// safe on that same basis: reconcileSelector runs synchronously on the
	// test's own goroutine and starts no goroutine that reads decideFn.
	decideFn func(sourceChoice) (sourceKind, string)
	// linkProbe reports the SRT layer's view of one of this programme's
	// publishers -- RTT and interval loss -- for degraded-link failover (#6).
	// The shared SRT listener lives on the Manager, not here, so the Manager
	// hands this in before Start; nil (an engine built outside a manager, or a
	// test) means no link statistics, which is exactly an RTMP primary's case:
	// RTT and loss thresholds never trip and bitrate is still measured from the
	// hub. Set before anything concurrent exists and never written again.
	linkProbe func(sourceID int64, backup bool) (linkHealth, bool)
	// previewSeen is the last playlist request and previewAt the last start
	// attempt; together they drive on-demand start and idle stop.
	previewSeen time.Time
	previewAt   time.Time
	// stopped closes the door on a playlist request that arrives while the
	// engine is shutting down, which would otherwise leave an orphan encoder.
	stopped bool
	// afterPublish, when set, runs in the window between a destination being
	// published into e.dests and its process being started -- the gap e.stopped
	// cannot close, because a Stop that lands inside it passes the guard and
	// then tears down a process that has not started yet.
	//
	// A seam rather than a sleep: the window is a few instructions wide and no
	// timing test could sit in it reliably. Set before anything concurrent
	// exists and never written again, on the same basis decideFn above is safe.
	// Nil in production, and the two reads are one nil check per destination
	// start.
	afterPublish func()

	// beforePublish, when set, runs immediately before a sidecar takes e.mu to
	// publish itself -- the window in which a Stop can land between an earlier
	// e.stopped read and the assignment that would orphan the process.
	//
	// Same argument as afterPublish above: the window is a few instructions
	// wide and no timing test could sit in it reliably. Used only by
	// startPreviewLocked, which is the one guarded site whose window cannot be
	// reached by setting e.stopped up front -- it reads the flag early, and an
	// engine already stopped returns there instead of reaching the publish.
	// Nil in production, one nil check per preview start.
	beforePublish func()

	// beforeHubRead, when set, runs after startPreviewLocked has taken a relay
	// port and immediately before it reads the hub it means to subscribe to.
	//
	// Same argument as beforePublish, for the window one step earlier.
	// previewFlowing -- called a few lines above that read -- itself returns
	// false when downstreamHub() is nil, so an engine with no hub set up front
	// never reaches the read: it returns before allocating anything, and a test
	// written that way passes against a leaking build. The window exists only
	// because the hub can go away BETWEEN those two calls, which a failover
	// does and no arrangement of initial state can reproduce.
	// Nil in production, one nil check per preview start.
	beforeHubRead func()

	// beforeDrainStatus runs in finishDrain just before its closing
	// publishStatus, the store read that must not outlive Stop. A test parks
	// the drain goroutine there to prove Stop waits for it. Nil in production.
	beforeDrainStatus func()

	ctx    context.Context // NOSONAR godre:S8242: the engine's lifetime ctx, WithCancel of Start's ctx; StopWithin cancels it and waits on wg for every background loop it started
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// destination is one running output.
type destination struct {
	row *db.Destination
	// capt is the destination's SEI stage, when its row asks for one. Its hub is
	// what the FFmpeg reads; see destination.readHub.
	capt     *destCaption
	proc     *supervisor.Process
	port     int
	subName  string
	compiled routing.Result
	// graph is the graph the primary process is spawned from, shared with its
	// NextArgs so respawns carry the last live level. See live_gains.go.
	graph *graphHolder
	// argv builds the primary's command lines. See destArgv.
	argv *destArgv
	// hub is where this destination reads from: the ingest hub for a
	// passthrough destination, its rendition's own hub otherwise. Held so
	// teardown unsubscribes from the same hub it subscribed to.
	hub *relay.Hub
	// watch says whether media has ever moved through this child. Read by the
	// #674 re-probe: a destination that has NEVER published is the one that may
	// have characterised its input before the ingest carried audio. One that
	// has published is riding a switch and must not be disturbed.
	watch *destWatch
	// spec is a hash of everything that would require a restart. Comparing it
	// is what keeps an unrelated edit from cycling a healthy stream.
	spec string
	err  string

	// The redundant output, when this destination has one. A SEPARATE
	// supervised process on a separate subscription and port, which is what
	// makes "the backup cannot take the primary down" true rather than hopeful
	// -- the supervisor restarts each independently and neither stops the
	// other.
	backup     *supervisor.Process
	backupPort int
	backupSub  string
	// backupGraph is the graph the backup process is spawned from, for the same
	// reason as graph.
	backupGraph *graphHolder
	// backupWatch is watch for the backup process: whether media has ever moved
	// through it, so the #674 re-probe can restart a backup that characterised
	// its input before the ingest carried audio, as it does the primary.
	backupWatch *destWatch
	// backupSpec is the backup's OWN restart hash, deliberately not derived
	// from spec. The two must cycle independently: a rotated backup key has to
	// restart only the backup, and nothing about the backup may ever restart
	// the primary.
	backupSpec string
	// backupErr explains why there is no backup when one was asked for --
	// no endpoint offered, or no relay port left. Reported rather than logged
	// alone, because an operator who enabled redundancy and silently did not
	// get it is worse off than one who never tried.
	backupErr string

	// multitrack is what the Enhanced Broadcasting negotiation for THIS start
	// decided. Zero for every destination that did not ask, which is nearly
	// all of them.
	//
	// HELD RATHER THAN ONLY LOGGED, because the operator's question is "what is
	// this destination doing right now" and a line that scrolled past at
	// go-live cannot answer it. It is written once, on the start that produced
	// it, and never mutated -- Status hands these pointers out and reads them
	// after dropping the lock, which is only safe while a published destination
	// never changes again.
	multitrack mtDecision
	// vodDropped explains why this destination's second audio mix is not on the
	// wire, empty when there is nothing to explain. Separate from multitrack
	// because the two have different causes: the pair can be refused with no
	// negotiation attempted at all.
	vodDropped string

	// delay is this destination's broadcast delay (#11), nil when it has none.
	// When set, the FFmpeg and the backup read delay.hub, and hub above stays
	// the UPSTREAM hub the line reads -- which is what keepDestination compares,
	// so a replaced upstream re-points the line instead of restarting it.
	delay *destDelay
}

// rendition is one running shared video encode.
//
// It reads the ingest hub, re-encodes VIDEO ONLY — every audio track is copied
// through untouched — and publishes to a hub of its own, which its destinations
// subscribe to instead of the ingest's. That is what lets N destinations share
// one encode while each still applies its own audio routing graph.
type rendition struct {
	row  *db.Rendition
	proc *supervisor.Process
	// hub is this rendition's own relay, the one its destinations read.
	hub *relay.Hub
	// in is the relay this encode READS: the ingest's, or the silence tier's
	// when one is synthesising a track for a video-only ingest. Held so
	// teardown unsubscribes from the same hub it subscribed to.
	in *relay.Hub
	// port and subName are its subscription on `in`, i.e. its input.
	port    int
	subName string
	// spec plays the same role as a destination's: a hash of everything the
	// encode's command line depends on, so editing an unrelated rendition or
	// renaming this one never cycles a live encode.
	spec string
	err  string
}

// New creates the engine and binds the relay hub.
// New builds the engine for one source.
//
// alloc is shared across every engine on purpose. Each one used to mint its own
// PortAllocator over the same base and span, which is harmless with a single
// engine and a silent disaster with two: both would hand out the same relay
// ports and the second programme's destinations would bind onto the first
// programme's traffic. Pass one allocator, or pass nil for a private one when
// there genuinely is only one engine (tests).
//
// host is shared for the same kind of reason and is read, never run, here: it
// describes the BOX, so N engines sampling it produced N identical readings a
// second and an unscoped API read reported whichever engine it reached. The
// manager owns the one sampler and runs it. Nil is allowed and means this
// engine publishes an empty host block on its telemetry frame, which is what a
// test engine built outside a manager gets.
func New(log *slog.Logger, cfg config.Config, store *db.DB, tools *ffmpeg.Tools, bus *events.Broker, sourceID int64, alloc *relay.PortAllocator, host *stats.Host) (*Engine, error) { // NOSONAR go:S107: the constructor takes each collaborator explicitly (eight parameters, logger to host stats); its nine call sites are manager.go, which passes the live port allocator and host stats, and eight test builds across five files that pass nil for both, so a params struct would only move the list
	hub, err := relay.New(log, 0)
	if err != nil {
		return nil, err
	}
	if alloc == nil {
		alloc = relay.NewPortAllocator(relayPortBase, relayPortSpan)
	}

	e := &Engine{
		sourceID:   sourceID,
		log:        log,
		cfg:        cfg,
		store:      store,
		tools:      tools,
		bus:        bus,
		hub:        hub,
		alloc:      alloc,
		host:       host,
		dests:      map[int64]*destination{},
		rends:      map[int64]*rendition{},
		loud:       map[loudKey]*loudnessMon{},
		rolledOver: map[int64]string{},
		retiring:   map[int64]*destination{},
		draining:   map[int64]*destination{},
		drains:     newDrainRegistry(),
		loudStore:  meters.NewStore(),
		playProcs:  map[string]*supervisor.Process{},
		// Promoted fields cannot be set in a composite literal; the placeholder
		// goes in just below.
		sourceState: sourceState{source: routing.DefaultSource()},
		// The clip buffer is described in full but switched OFF, so an upgrade
		// changes nothing at all about how much memory this process holds.
		// SetClipBuffer is what turns it on. See reconcileClips.
		clipCfg: clips.Config{
			Dir:           filepath.Join(cfg.RecordingsDir(), clips.Subdir),
			WindowSeconds: clips.DefaultWindowSeconds,
		}.Normalized(),
	}
	e.mon = stats.NewMonitor(hub.RxBytes)
	// THE ENGINE'S OWN RECORDING MANAGER, AND IT IS NOT THE MANAGER'S SHARED
	// ONE. Do not merge the pair.
	//
	// Both point at the same directory — there is one recordings directory per
	// install, not one per programme — so it is tempting to keep only the
	// shared instance. The two options below are what makes that wrong:
	//
	//	WithFFprobe measures finished segments, which only the engine that
	//	WROTE them has any business doing.
	//
	//	WithStorageGuard is ENGINE-SCOPED and is the whole reason this one
	//	exists: e.onStorage halts and resumes THIS engine's recorder child. A
	//	shared manager would have to halt every programme on the box because
	//	one volume filled, or halt none.
	//
	// Manager.Recordings() is the read-only counterpart the API asks for
	// usage, deletes and path confinement, so that those answers do not depend
	// on which engine is running, or on one running at all.
	e.recman = recording.New(log, store, cfg.RecordingsDir(), func() {
		bus.Publish(events.TypeRecordings, nil)
	},
		recording.WithFFprobe(tools.FFprobe),
		// No programme is handed to the manager: a recording's programme is in
		// the filename startRecorder gives it (recording.SegmentPattern). A
		// per-manager one was stamped on every file in the SHARED directory by
		// every engine's scan, so attributions flapped between programmes.
		recording.WithStorageGuard(e.onStorage),
	)
	e.play = playout.New(playout.Deps{
		Log: log,
		// This programme's own root, never the shared one. See
		// Config.PlayoutDirFor: two engines muxing into one directory overwrote
		// each other's segments and made playout.sourceId meaningless.
		Dir:   cfg.PlayoutDirFor(sourceID),
		Ports: e.alloc,
		// The manager never imports internal/supervisor; it asks for a child
		// and the engine decides what a child is. That is what keeps a playout
		// muxer on the same log sink, state callbacks and restart policy as
		// every other process in the pipeline.
		Spawn: func(name string, args []string, wake func()) playout.Runner {
			spec := e.relayConsumerSpec(relayConsumer{name: name, sub: name, kind: procname.KindPlayout, args: args})
			// The manager owns the subscription, so it owns the wake.
			spec.WakeOnStop = wake
			return &playoutProc{e: e, name: name, Process: supervisor.New(e.log, spec)}
		},
	})
	// Both read their configuration from the database on every pass, so a rule
	// or a schedule added later takes effect without a restart, and a server
	// with neither configured does no work beyond one cheap sweep.
	// The timeline is written from the notifier's own goroutine, so the
	// database may be slow without touching the reconcile loop. A nil store
	// (tests that build an engine without one) gets no recorder at all, rather
	// than one that discards: a recorder opens the sweep gate (sweepWanted),
	// and a sink with nowhere to write is not a consumer worth sweeping for.
	var alertOpts []alerts.Option
	if store != nil {
		alertOpts = append(alertOpts, alerts.WithRecorder(func(ev alerts.Event) {
			if err := store.RecordTimelineEvent(timelineEventOf(ev)); err != nil {
				log.Warn("timeline record failed", "type", ev.Type, "err", err)
			}
		}))
	}
	e.alerter = alerts.New(log, store, alertOpts...)
	e.alertWatch = alerts.NewWatcher(alerts.WatchConfig{})
	// Named from the source row on the first sweep; SourceRef starts with the
	// id alone so an event raised before that still identifies its programme.
	e.hookWatch = hooks.NewWatcher(hooks.SourceRef{ID: sourceID}, hooks.WatchConfig{})
	e.streamWatch = eventstream.NewWatcher()
	e.loadClipBuffer()
	return e, nil
}

// loadClipBuffer restores this programme's stored clip-buffer switch and window
// (app-council A14), so a restart comes back the way the operator left it
// instead of quietly off.
//
// In New rather than in Start or effectiveSettings: it is read once per engine,
// before the first reconcile can act on it, and never again -- SetClipBuffer
// keeps memory and storage in step from then on. A failed read is logged and
// leaves the buffer off, the state every install had before this was stored: an
// engine that will not build because of a convenience switch would take the
// whole programme off air over it.
func (e *Engine) loadClipBuffer() {
	if e.store == nil {
		return
	}
	stored, err := e.store.GetSourceClipBuffer(e.sourceID)
	if err != nil {
		e.log.Warn("clip buffer setting unreadable; leaving the buffer off",
			"source", e.sourceID, "err", err)
		return
	}
	cfg := e.clipCfg
	if stored.WindowSeconds >= clips.MinWindowSeconds && stored.WindowSeconds <= clips.MaxWindowSeconds {
		cfg.WindowSeconds = stored.WindowSeconds
	}
	e.mu.Lock()
	e.clipCfg = cfg.Normalized()
	e.clipOn = stored.Enabled
	e.mu.Unlock()
}

// Playout exposes the public origin so the API can mount its media handler and
// render its status.
func (e *Engine) Playout() *playout.Manager {
	e.requireEngine("Playout")
	return e.play
}

// playoutProc is a supervised child the playout manager owns, registered with
// the engine for the lifetime the manager runs it.
//
// The registration is what puts a playout muxer on the monitoring page beside
// the ingest and the destinations. It hangs off Start/Stop rather than off
// Reconcile because the manager's teardown is the only event that reliably
// means "this child is gone" — polling states would leave a stopped variant
// listed as a ghost until something else happened to look.
type playoutProc struct {
	*supervisor.Process
	e    *Engine
	name string
}

func (p *playoutProc) Start() {
	p.e.mu.Lock()
	p.e.playProcs[p.name] = p.Process
	p.e.mu.Unlock()
	p.Process.Start()
}

func (p *playoutProc) Stop(ctx context.Context) error {
	p.e.mu.Lock()
	// Only if it is still ours: a restarted variant registers its replacement
	// under the same name before the old one is torn down.
	if p.e.playProcs[p.name] == p.Process {
		delete(p.e.playProcs, p.name)
	}
	p.e.mu.Unlock()
	return p.Process.Stop(ctx)
}

// Hub exposes the relay for the monitoring endpoint.
// requireEngine is how the refusing half of the nil-receiver contract says no.
//
// #440. These methods must panic on a nil receiver -- see nilEngineAnswers in
// nil_receiver_reads_test.go for why each one refuses rather than answers --
// and until now they did it by DEREFERENCING the nil, which on amd64 is a
// hardware fault rather than a Go panic.
//
// On Windows that is not equivalent. A hardware nil check raises a real
// EXCEPTION_ACCESS_VIOLATION, and Go's recovery from one writes below the
// goroutine's stack into the adjacent heap span: golang/go#81238, open, filed
// 2026-08-31. Windows dispatches the exception on the goroutine's own stack,
// the kernel CONTEXT is about 11.5 kB on Intel AMX hosts against 3.4 kB on AMD,
// and the runtime reserves stackSystem = 4096. The corruption surfaces later,
// somewhere unrelated, as `found pointer to free object` or `s.allocCount !=
// s.nelems` or a fault inside the collector -- fifteen times in 1,607 Windows
// CI runs, always in this package, never on Unix, because Unix delivers signals
// on a signal stack and never on the goroutine's.
//
// TestANilEngineAnswersTheReadsAndRefusesEverythingElse calls all 21 of these
// on a nil receiver through reflect and recovers, so CI took the fault on every
// run and the host lottery decided whether it corrupted anything.
//
// An explicit panic is a SOFTWARE panic: no exception, no dispatch, nothing to
// recover badly. The contract is unchanged -- the same methods refuse, with the
// same recover() behaviour at every call site -- and this is worth doing on its
// own merits regardless of the upstream fix, because a nil receiver that names
// itself beats one that segfaults.
//
// CALLED, NOT INLINED AS 21 COPIES OF AN if. A method call on a nil pointer
// receiver is legal Go; only touching a field faults. So this runs before any
// dereference in each caller.
func (e *Engine) requireEngine(method string) {
	if e == nil {
		panic("engine: " + method + " called on a nil *Engine; this install has no programme")
	}
}

func (e *Engine) Hub() *relay.Hub {
	e.requireEngine("Hub")
	return e.hub
}

// BackupHub is the failover backup's relay, or nil when no backup is running.
//
// Exposed for the same reason Hub is: the one-port SRT listener lives on the
// manager and delivers into whichever hub the presented token belongs to. A
// backup encoder addresses `<token>.backup`, so the manager needs somewhere to
// put those datagrams.
func (e *Engine) BackupHub() *relay.Hub {
	e.requireEngine("BackupHub")
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.backup == nil {
		return nil
	}
	return e.backup.hub
}

// Monitor exposes host/bitrate stats.
func (e *Engine) Monitor() *stats.Monitor {
	e.requireEngine("Monitor")
	return e.mon
}

// ingestLiveGrace is how long after the last non-zero bitrate sample the ingest
// is still called live. The monitor samples once a second, so this is two
// missed samples — short enough to release the queue promptly when a broadcast
// ends, long enough not to flap on one late tick.
const ingestLiveGrace = 3 * time.Second

// IngestLive reports whether a stream is arriving right now.
//
// Read from the bitrate series rather than from process state, for the reason
// probeLoop spells out: an SRT or RTMP listener sits in "running" for as long
// as it waits for a publisher, which is a different question from "is the
// source arriving". This is the predicate the background-job governor gates
// every heavy task on, so it has to be a bytes-are-flowing answer or the
// governor would refuse to run anything for as long as the server was up.
//
// The monitor already samples the hub at 1 Hz for the bitrate graph; nothing
// here adds a second sampler.
func (e *Engine) IngestLive() bool {
	e.requireEngine("IngestLive")
	return ingestLive(e.mon.Bitrate(), time.Now())
}

// RecorderRunning reports whether this engine has a recorder child right now.
//
// The slot, not recording.enabled: reconcileRecorder empties it when the
// setting goes off AND when the free-space floor halts recording with the
// setting still on, which is the case the setting cannot see. It is what the
// shared recording manager's delete guard asks through Manager.RecorderRunning
// -- see recording.WithRecorderProbe.
//
// A child that has left the slot but not yet exited still counts. The slot is
// emptied before Stop is called, and the child goes on writing its segment
// until it has finalised the file -- seconds normally, up to stopTimeout. A
// delete guard told "no recorder" in that window unlinks a file being written.
func (e *Engine) RecorderRunning() bool {
	e.requireEngine("RecorderRunning")
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.recorder != nil || e.recorderStopping > 0
}

// recorderStopped is the end of a recorder child's stop: the counterpart of
// the recorderStopping increment made where it left the slot.
func (e *Engine) recorderStopped() {
	e.mu.Lock()
	e.recorderStopping--
	e.mu.Unlock()
}

// ingestLive is the decision on its own, so every boundary of it is a table
// test rather than a two-second sleep against a real monitor.
func ingestLive(samples []stats.Sample, now time.Time) bool {
	if len(samples) == 0 {
		return false
	}
	last := samples[len(samples)-1]
	return last.Kbps > 0 && now.Sub(last.Time) < ingestLiveGrace
}

// GPUBusy reports whether the live path is currently occupying a hardware
// encoder, which is the signal that stops a transcode from queueing behind the
// broadcast for the same silicon.
//
// Conservative in the permissive direction on purpose: an encoder name this
// build did not probe successfully counts as software, so an unrecognised
// encoder leaves background work RUNNING rather than blocking it forever on a
// GPU nobody can prove is busy.
func (e *Engine) GPUBusy() bool { return gpuBusy(e.Status().Renditions) }

func gpuBusy(rends []RenditionStatus) bool {
	for _, r := range rends {
		if r.Process == nil || r.Process.State != supervisor.StateRunning {
			continue
		}
		if r.Encoder != db.EncoderX264 && r.Encoder != db.EncoderX265 {
			return true
		}
	}
	return false
}

// Recordings exposes the recording manager.
func (e *Engine) Recordings() *recording.Manager {
	e.requireEngine("Recordings")
	return e.recman
}

// Tools exposes the detected FFmpeg.
//
// The API reads Manager.Tools() instead: the detection is install-wide and
// every engine was handed the same pointer, so asking an engine for it meant a
// build without one could not answer a question that has nothing to do with a
// programme.
func (e *Engine) Tools() *ffmpeg.Tools {
	e.requireEngine("Tools")
	return e.tools
}

// hostSystem is the box's resource snapshot, taken from the sampler the
// manager owns. An engine built outside a manager has none and publishes an
// empty block rather than starting a second sampler; see New.
func (e *Engine) hostSystem() stats.System {
	if e.host == nil {
		return stats.System{}
	}
	return e.host.System()
}

// Start brings the pipeline up and begins the background loops.
func (e *Engine) Start(ctx context.Context) error {
	e.ctx, e.cancel = context.WithCancel(ctx)

	settings, err := e.effectiveSettings()
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.settings = settings
	e.mu.Unlock()

	e.wg.Add(3)
	go func() { defer e.wg.Done(); e.mon.Run(e.ctx) }()
	go func() { defer e.wg.Done(); e.recman.Run(e.ctx, e.currentRecordingSettings) }()
	go func() { defer e.wg.Done(); e.probeLoop(e.ctx) }()

	e.wg.Add(1)
	go func() { defer e.wg.Done(); e.statsLoop(e.ctx) }()

	e.wg.Add(1)
	go func() { defer e.wg.Done(); e.previewLoop(e.ctx) }()

	// The failover detector. It runs whether or not the tier is enabled and
	// returns immediately when it is not, so switching failover on takes effect
	// without a restart.
	e.wg.Add(1)
	go func() { defer e.wg.Done(); e.selectorLoop(e.ctx) }()

	// The playout sweeper: the muxers prune their own windows, but a restart
	// orphans the previous run's segments and nothing else would collect them.
	e.wg.Add(1)
	go func() { defer e.wg.Done(); e.play.Run(e.ctx) }()

	// Alerting is two goroutines that never touch each other's state: the
	// notifier owns the network and the sweep owns the transitions. The
	// scheduler is a third, and writes nothing but the enabled flag.
	if e.alerter != nil {
		e.wg.Add(2)
		go func() { defer e.wg.Done(); e.alerter.Run(e.ctx) }()
		go func() { defer e.wg.Done(); e.observeLoop(e.ctx) }()
	}

	return e.Reconcile()
}

// Stop tears every child down in dependency order and closes the relay.
// Stop tears the engine down within ShutdownBudget.
//
// Kept for callers that have no deadline of their own -- tests, and the
// single-engine paths in Manager. Anything shutting the PROCESS down must use
// StopWithin and share one context, or the per-engine budgets add up past
// what systemd allows. See shutdown_budget.go. #645.
func (e *Engine) Stop() {
	e.requireEngine("Stop")
	ctx, cancel := context.WithTimeout(context.Background(), ShutdownBudget)
	defer cancel()
	e.StopWithin(ctx)
}

// StopWithin tears the engine down inside the caller's deadline.
//
// The context is the WHOLE process's remaining shutdown time, not this
// engine's share of it. Engines are stopped concurrently precisely so that
// sharing one deadline does not mean dividing it.
func (e *Engine) StopWithin(ctx context.Context) {
	if e.cancel != nil {
		e.cancel()
	}

	// Consumers first, then the renditions they read, then the ingest. Stopping
	// an upstream first would make everything below it log a spurious "input
	// ended" as it dies.
	//
	// previewMu is taken ahead of e.mu, matching the order every other preview
	// path uses, so an in-flight playlist request cannot spawn an encoder
	// between here and the teardown below. selMu is taken for the same reason
	// and in the same order: the failover sweep must not start a feed into a
	// hub this is about to close.
	e.previewMu.Lock()
	e.selMu.Lock()
	e.mu.Lock()
	e.stopped = true
	dests := slices.AppendSeq(make([]*destination, 0, len(e.dests)+len(e.draining)), maps.Values(e.dests))
	// Destinations still playing their delayed tail out are cut: a shutdown
	// cannot wait up to fifteen minutes, and left running they would be
	// FFmpegs publishing to a platform that nothing could find or stop. Taken
	// out of the map here, under the lock, so the drain goroutine finds them
	// gone and leaves the teardown to this path.
	for id, d := range e.draining {
		dests = append(dests, d)
		delete(e.draining, id)
		e.drains.remove(id, e)
	}
	// Kept for writingFiles: they leave the maps below and write until torn
	// down. A stopped process is not listed, so this is never cleared.
	e.closing = dests
	rends := slices.AppendSeq(make([]*rendition, 0, len(e.rends)), maps.Values(e.rends))
	// The measurement tiers come down with the consumers below, not after
	// them: an analyser reads a destination's hub and the clip buffer reads the
	// selector's, so both would spend the shutdown on a relay that had closed.
	monitors := slices.AppendSeq(make([]*loudnessMon, 0, len(e.loud)), maps.Values(e.loud))
	clipCap, clipPort, clipHub := e.clipCap, e.clipPort, e.clipHub
	// The captioner is a consumer of the same hub, so it comes down in the same
	// phase. Left running it would spend the shutdown transcribing a dead relay
	// with a whisper child still holding CPU.
	capt, captPort, captHub, captVTT := e.capt, e.captPort, e.captHub, e.captVTT
	e.capt, e.captPort, e.captHub, e.captVTT, e.captSig = nil, 0, nil, nil, ""
	e.loud = map[loudKey]*loudnessMon{}
	e.clipCap, e.clipPort, e.clipHub, e.clipSig = nil, 0, nil, ""
	silence := e.silence
	sel, backup, playlist := e.sel, e.backup, e.playlist
	recorder, preview, meters, ingest := e.recorder, e.preview, e.meters, e.ingest
	if recorder != nil {
		e.recorderStopping++
	}
	// THEIR PORTS AND HUBS TOO. #707. These three used to be collected as bare
	// processes and stopped with a helper that only calls Stop, so their relay
	// ports and hub subscriptions were never given back -- unlike every other
	// consumer, which goes through a teardown that releases both. Collected
	// here, under the same lock, and released after the stops below.
	auxPorts := []int{e.recorderPort, e.previewPort, e.metersPort}
	auxSubs := []auxSub{
		{e.hub, recorderSubName},
		{hubOr(e.previewHub, e.hub), previewSubName},
		{hubOr(e.metersHub, e.hub), metersSubName},
	}
	e.recorderPort, e.previewPort, e.metersPort = 0, 0, 0
	e.previewHub, e.metersHub = nil, nil
	e.recorderSig, e.previewSig, e.metersSig = "", "", ""
	e.dests = map[int64]*destination{}
	e.rends = map[int64]*rendition{}
	e.silence = nil
	e.sel, e.backup, e.playlist = nil, nil, nil
	e.recorder, e.preview, e.meters, e.ingest = nil, nil, nil, nil
	e.mu.Unlock()
	e.selMu.Unlock()
	e.previewMu.Unlock()

	var wg sync.WaitGroup
	stop := func(p *supervisor.Process) {
		if p == nil {
			return
		}
		wg.Add(1)
		go func() { defer wg.Done(); _ = p.Stop(ctx) }()
	}
	e.teardownDestsAsync(&wg, dests)
	for _, m := range monitors {
		mon := m
		wg.Add(1)
		go func() { defer wg.Done(); e.teardownLoudness(mon) }()
	}
	e.teardownClips(clipCap, clipPort, clipHub)
	// In parallel with the destination stops: the captioner's whisper child can
	// take a couple of seconds to reap, and there is nothing to be gained by
	// waiting for it before starting everything else.
	wg.Add(1)
	go func() { defer wg.Done(); e.teardownCaptions(capt, captPort, captHub, captVTT) }()
	e.closeCaptionPosters()
	if recorder != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer e.recorderStopped()
			_ = recorder.Stop(ctx)
		}()
		e.streamRecording(false, "the programme was stopped")
	}
	stop(preview)
	stop(meters)
	// A playout variant is a rendition consumer exactly as a destination is, so
	// it belongs in this phase and not the next one: torn down after the
	// rendition tier, it would spend the shutdown reading a closed hub.
	wg.Add(1)
	go func() { defer wg.Done(); e.play.Stop() }()
	wg.Wait()

	// Only now that no destination is reading them: a rendition whose hub
	// closed under a live destination would leave it spinning on a dead relay
	// for as long as the shutdown takes.
	for _, r := range rends {
		stop(r.proc)
	}
	wg.Wait()
	for _, r := range rends {
		e.releaseStoppedRendition(r)
	}
	e.releaseAuxPorts(auxPorts, auxSubs)

	// One more level up. The order here is the same dependency chain the
	// reconcile uses, read from the bottom: the renditions above were reading
	// the selector's hub, the selector's feed was reading the silence tier's or
	// the backup's, and each can only go once the thing that reads it has.
	e.teardownStoppedSelector(sel)
	e.teardownSilence(silence)
	e.teardownBackup(backup)
	// The same level as the backup and torn down with it: both are hubs the
	// selector's feed reads, and the feed above has already gone. A tier left
	// here would hold a UDP socket and an FFmpeg child past shutdown.
	e.teardownPlaylist(playlist)

	if ingest != nil {
		_ = ingest.Stop(ctx)
	}

	e.wg.Wait()
	// After observeLoop has returned, so no sweep can claim the disk again
	// behind this. A stopped engine's watcher will never report the recovery,
	// and a claim it left on the shared gate would swallow the next disk.low
	// from an engine that is alive. See alerts.InstallGate.
	e.releaseAlertGate()
	_ = e.hub.Close()
	// After every child is gone, so the queued tail of their stderr is flushed
	// rather than dropped.
	if sink := e.sink.Swap(nil); sink != nil {
		_ = sink.Close()
	}
	// THE POST-CONDITION, and it is the device rather than the fix. #707.
	//
	// The fix above gives four kinds their ports back. This says so out loud if
	// a FIFTH is ever added and does not -- which is the mistake that was
	// available, and the one that produced a silent three-ports-per-delete leak
	// out of a 500-port pool shared across every engine.
	//
	// Reported rather than fatal: a shutdown is the wrong moment to panic, and
	// a leaked port costs one slot rather than correctness. But it is at Error,
	// because the alternative is discovering it when Allocate starts failing
	// everywhere at once and reads as an unrelated fault.
	e.reportLeakedPorts()
	e.log.Info("engine stopped")
}

// reportLeakedPorts logs any relay port still held after shutdown.
func (e *Engine) reportLeakedPorts() {
	if n := e.heldPortCount(); n > 0 {
		e.log.Error("engine shutdown did not return every relay port it held; "+
			"the pool is shared across all engines and these are gone until restart",
			"leaked", n)
	}
}

// teardownDestsAsync takes every destination down in parallel, each on wg.
//
// Through teardownDest rather than a second stop path, so there is exactly
// one definition of "take a destination down" -- and so the REDUNDANT
// output goes down with it.
//
// Stopping d.proc alone was worse than a leak. The backup is built with
// supervisor.Spec{AutoRestart: true}, so the orphan did not exit: it went on
// reconnecting to the platform's backup ingest for ever, from a process in
// no map and on no monitoring page, and its relay port -- one of the 500
// shared across every source engine -- was never released. Deleting a
// SOURCE reaches this same code (Manager.Sync deletes the engine and calls
// Stop) while the daemon keeps running, so an operator who deleted a source
// was still publishing to Facebook from something nothing could see.
func (e *Engine) teardownDestsAsync(wg *sync.WaitGroup, dests []*destination) {
	for _, d := range dests {
		dest := d
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.teardownDest(dest)
			// A drain this took over: whoever is waiting in CutDelay hears it
			// only now that the child is down.
			if dest.delay != nil {
				dest.delay.finish()
			}
		}()
	}
}

// auxSub is the hub subscription one of the recorder, preview and meters
// consumers holds.
type auxSub struct {
	hub  *relay.Hub
	name string
}

// releaseStoppedRendition gives back a stopped rendition's input subscription
// and port and closes its output hub.
func (e *Engine) releaseStoppedRendition(r *rendition) {
	// #707. The rendition's own subscription and port, which this loop used
	// to skip: it closed the output hub and stopped the process, and left
	// the INPUT subscription and the port behind. teardownRendition does
	// both; this path did not, and renditions are the per-source multiplier
	// on the leak.
	if r.subName != "" {
		in := r.in
		if in == nil {
			in = e.hub
		}
		in.Unsubscribe(r.subName)
	}
	e.releasePort(r.port)
	if r.hub != nil {
		_ = r.hub.Close()
	}
}

// releaseAuxPorts gives back the recorder's, preview's and meters' relay ports
// and subscriptions. ports[i] pairs with subs[i].
func (e *Engine) releaseAuxPorts(ports []int, subs []auxSub) {
	for i, p := range ports {
		// ONLY WHAT SUBSCRIBED. A consumer holds its relay port exactly when it
		// subscribed, so port 0 means it never started -- the normal case on an
		// idle engine, where nothing was publishing. Unsubscribing it anyway
		// asked the hub to remove a name it never had, which the hub reports at
		// ERROR (#711: that is how a subscription used to outlive its process),
		// so every clean restart of an idle server raised three false alarms on
		// the one line that must stay trustworthy.
		if p == 0 {
			continue
		}
		if sub := subs[i]; sub.hub != nil {
			sub.hub.Unsubscribe(sub.name)
		}
		e.releasePort(p)
	}
}

// teardownStoppedSelector takes down the selector's feed and closes its hub.
func (e *Engine) teardownStoppedSelector(sel *selector) {
	if sel == nil {
		return
	}
	e.teardownFeed(sel.feed)
	if sel.hub != nil {
		_ = sel.hub.Close()
	}
}

func (e *Engine) currentRecordingSettings() db.RecordingSettings {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.settings.Recording
}

// Settings returns the live settings snapshot.
func (e *Engine) Settings() db.Settings {
	e.requireEngine("Settings")
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.settings
}

// logSink is the LogWriter handed to every child. It indirects through the
// engine rather than naming a *FileSink directly, so turning persistence on
// starts filling the file for children that are already running.
type logSink struct{ e *Engine }

func (s logSink) WriteLog(l supervisor.LogLine) {
	if f := s.e.sink.Load(); f != nil {
		f.WriteLog(l)
	}
}

// applyLogging opens, closes or re-opens the persistent process log to match
// settings. A rotation limit change re-opens rather than adjusts, so the file
// on disk always obeys the limits it is labelled with.
func (e *Engine) applyLogging(s db.LoggingSettings) {
	e.sinkMu.Lock()
	defer e.sinkMu.Unlock()

	if s == e.sinkCfg {
		return
	}
	e.sinkCfg = s

	if old := e.sink.Swap(nil); old != nil {
		_ = old.Close()
	}
	if !s.PersistProcessLogs {
		return
	}

	f, err := supervisor.NewFileSink(e.log, filepath.Join(e.cfg.DataDir, "logs"), s.MaxFileMB, s.MaxFiles)
	if err != nil {
		// Not fatal: the in-memory ring still has the last few hundred lines,
		// which is what the UI reads.
		e.log.Error("cannot open process log; logs stay in memory only", "err", err)
		return
	}
	e.sink.Store(f)
	e.log.Info("persisting process logs", "path", f.Path())
}

// onStorage reacts to the recording free-space guard. Halting stops the
// recorder, and holds every destination that writes a file, rather than letting
// them write until the volume is full and takes the database down with it.
func (e *Engine) onStorage(st recording.StorageState) {
	if st.Halted {
		e.log.Warn("stopping recorder", "reason", st.Reason)
	} else {
		e.log.Info("free space recovered; restarting recorder")
	}
	// UNDER reconcileMu, like every other production caller.
	//
	// This was the last one that skipped it, and free-space recovery is exactly
	// when a reconcile is likely to be in flight: the sweeper that frees the
	// space also fires onChange. Two passes then reached reconcileRecorder at
	// once, both read e.recorderSig unlocked, and both concluded the recorder
	// needed starting -- two FFmpegs writing the same segment pattern, one of
	// them an orphan holding a relay port that Stop cannot reach because only
	// the second is in e.recorder.
	//
	// Safe to take here: the guard fires from the recording manager's own
	// 30-second sweep goroutine, and nothing on the Reconcile path calls into
	// it, so this can never be re-entered from inside a reconcile.
	e.reconcileMu.Lock()
	e.reconcileRecorder(e.Settings())
	e.reconcileMu.Unlock()
	e.followStorageInFileDestinations(st.Halted)
	e.publishStatus()
}

// followStorageInFileDestinations stops or restores the destinations that write
// files. planDestinations holds the verdict, so a reconcile does the work, and
// it is only run when there is such a destination. Not under reconcileMu:
// Reconcile takes it.
func (e *Engine) followStorageInFileDestinations(halted bool) {
	var found bool
	var draining []int64
	writes := func(d *destination) bool { return d != nil && d.row != nil && destWritesAFile(d.row) }
	e.mu.RLock()
	stopped := e.stopped
	for _, d := range e.dests {
		found = found || writes(d)
	}
	for id, d := range e.draining {
		if halted && writes(d) {
			draining = append(draining, id)
		}
	}
	e.mu.RUnlock()
	if stopped {
		return
	}
	// A delayed tail still playing out is writing too, and can for minutes.
	for _, id := range draining {
		e.CutDelay(id)
	}
	if !found {
		return
	}
	if err := e.reconcile(false); err != nil {
		e.log.Error("free-space guard: could not update the file destinations", "err", err)
	}
}

// ---------------------------------------------------------------- reconcile

// effectiveSettings returns the global settings with this engine's own ingest
// overlaid on top.
//
// Everything except the ingest block stays genuinely global -- recording paths,
// logging, meter intervals, post-production policy are properties of the
// install, not of one programme. The ingest is the one part that differs per
// source, so overlaying it here means every existing reader of
// settings.Ingest keeps working unchanged and no caller has to learn that
// sources exist.
//
// A source row that has gone missing falls back to the settings ingest rather
// than failing the reconcile. That is the fail-open direction: an engine that
// keeps running on its last known configuration is recoverable, and one that
// refuses to reconcile takes the stream down over a database read.
func (e *Engine) effectiveSettings() (db.Settings, error) {
	settings, err := e.store.GetSettings()
	if err != nil {
		return settings, err
	}
	src, err := e.store.GetSource(e.sourceID)
	if err != nil {
		e.log.Warn("source row unavailable; keeping the settings ingest",
			"source", e.sourceID, "err", err)
		return settings, nil
	}
	settings.Ingest = src.Ingest

	// Cached here rather than read on demand because Status() is assembled on
	// every WebSocket push and on every telemetry tick, and the name changes
	// only when the operator renames the source -- which goes through a
	// reconcile.
	e.mu.Lock()
	e.sourceName = src.Name
	e.sourceToken = src.Token
	e.sourceDisabled = !src.Enabled
	e.mu.Unlock()

	return settings, nil
}

// ingestToken is the address this programme is reached at on the shared
// listeners. Empty until the first reconcile has read the row.
func (e *Engine) ingestToken() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.sourceToken
}

// SourceEnabled reports whether this programme's source row was enabled at
// the last reconcile. The scrape reads it for an SRT programme, whose ingest
// state is its listener's: a disabled source is refused by that listener.
func (e *Engine) SourceEnabled() bool {
	e.requireEngine("SourceEnabled")
	e.mu.RLock()
	defer e.mu.RUnlock()
	return !e.sourceDisabled
}

// SourceID reports which programme this engine owns, and 0 when there is no
// engine to ask. See Engine.Status for why the nil receiver is answered.
//
// 0 is not a programme and no row ever carries it, so a caller that feeds this
// to the store gets "no such source" rather than a phantom one. That is the
// only reading of it that is safe, and it is why nothing here treats a returned
// id as a licence to write.
func (e *Engine) SourceID() int64 {
	if e == nil {
		return 0
	}
	return e.sourceID
}

// SourceName is the operator's label for this programme, empty until the first
// reconcile has read the row.
//
// It exists because every external consumer that groups by source needs a
// stable human-readable handle: an id is meaningless in an MQTT topic or on a
// Home Assistant entity, and the id is the only thing Status carried before.
func (e *Engine) SourceName() string {
	e.requireEngine("SourceName")
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.sourceName
}

// Reconcile makes the running processes match the database. It is safe to call
// repeatedly and from any handler.
//
// One reconcile at a time, for the whole of it. See Engine.reconcileMu: the
// per-tier locks are all dropped and retaken inside, so without this two
// callers can both observe a destination as missing and both start it, and the
// first of the two becomes an FFmpeg nothing can find or stop.
func (e *Engine) Reconcile() error {
	e.requireEngine("Reconcile")
	return e.reconcile(true)
}

// reconcile is Reconcile, with report false for the one pass nothing an
// operator saved caused: the free-space guard's. Its notes are dropped, and
// the last reload report stays the one a save produced.
func (e *Engine) reconcile(report bool) error {
	e.reconcileMu.Lock()
	defer e.reconcileMu.Unlock()
	e.reconciles.Add(1)

	settings, err := e.effectiveSettings()
	if err != nil {
		return err
	}
	// Installed before the first sub-reconcile and cleared after the last, so a
	// note raised by previewLoop or by the storage guard -- neither of which is
	// a consequence of anything an operator just saved -- is dropped rather
	// than reported as one.
	rec := newReloadRecorder()
	if report {
		e.reloadRec.Store(rec)
	}
	defer func() {
		if !report {
			return
		}
		e.reloadRec.Store(nil)
		rep := ReloadReport{SourceID: e.sourceID, SourceName: e.SourceName(), Notes: rec.snapshot()}
		e.lastReload.Store(&rep)
		// Nil-checked unlike the publishers around it. Those all run on paths
		// that only exist after New; this one runs on every Reconcile, and a
		// partially-built Engine in a test is a pattern this package already
		// uses -- it panicked exactly that way once during this work.
		if len(rep.Notes) > 0 && e.bus != nil {
			e.bus.Publish(eventReload, rep)
		}
	}()

	e.mu.Lock()
	prev := e.settings
	e.settings = settings
	e.mu.Unlock()

	e.applyLogging(settings.Logging)
	e.reconcileIngest(settings, prev)
	if err := e.reconcileDownstream(settings); err != nil {
		return err
	}
	e.publishStatus()
	return nil
}

// reconcileDownstream reconciles everything that reads what the ingest delivers
// and the outputs decide: the recorder and the meters, then the outputs, then
// the preview, clips, captions and loudness monitors that read the hub the
// outputs settled. The caller holds reconcileMu.
//
// ONE SEQUENCE, CALLED FROM TWO PLACES. Reconcile runs it after the ingest; the
// probe loop runs it when a measurement changes the layout, which is the path
// that starts destinations on every fresh install. The probe loop used to carry
// a hand-copied subset and then a hand-copied whole, and the copy drifted twice:
// it ran three steps and stopped, leaving #612 (a loudness monitor reported as
// enabled that no analyser ever served), and then it ran the recorder and the
// meters in the other order.
//
// An outputs error stops the sequence and is returned. The steps after it read
// the hub the outputs failed to settle, so running them would act on a decision
// that was never made; the next reconcile runs them. None of the others can fail
// the sequence: a measurement that will not start and a capture buffer that will
// not bind are both worth a log line and nothing more, and a destination must
// never be held back by either.
func (e *Engine) reconcileDownstream(settings db.Settings) error {
	e.reconcileRecorder(settings)
	e.reconcileMeters(settings)
	if err := e.reconcileOutputs(); err != nil {
		return err
	}
	// After the outputs, because these read the hub that the silence and
	// selector tiers decide, and reconcileOutputs is where that is settled.
	//
	// THE PREVIEW JOINED THIS LIST when it stopped reading the raw ingest hub.
	// Run before the outputs it compared its running encoder against the OLD
	// upstream, decided nothing had changed, and then the hub was swapped
	// underneath it -- leaving the preview subscribed to a tier that was no
	// longer on air. Clips and captions read the same hub for the same reason.
	e.reconcilePreview(settings)
	e.reconcileClips()
	e.reconcileCaptions()
	e.reconcileLoudness(settings)
	return nil
}

func (e *Engine) reconcileIngest(s, prev db.Settings) {
	// SRT has NO ingest process. The one-port listener is a Go server owned by
	// the manager: it accepts the publisher, matches the streamid against every
	// source's token, and delivers the datagrams straight into this engine's
	// hub. Spawning FFmpeg here as well would put two things on one socket --
	// and since the Go server binds first, the FFmpeg one would fail to bind
	// and crash-loop forever behind a listener that was working fine.
	//
	// That is not hypothetical: it is exactly what this did until the port was
	// made install-wide, and on a host whose FFmpeg lacks libsrt it hid behind
	// "Protocol not found" rather than showing itself as a conflict.
	//
	// A LAYOUT BELONGS TO THE TRANSPORT THAT DELIVERED IT.
	//
	// Checked here, above every early return below, because three of them exit
	// without reaching the reset that starting an ingest performs. Switching an
	// RTMP source to SRT took the first of them and left the RTMP stream's
	// layout in e.source, still flagged measured -- so reconcileOutputs planned
	// destinations against the previous transport's track list until the new
	// probe landed. A guard that refuses the placeholder and accepts a stale
	// real layout is worth very little.
	// TWO SEPARATE CONCERNS, and tangling them left a door open.
	//
	// Invalidating the layout only makes sense if there IS one, so that half is
	// rightly gated on measured. Bumping the generation is not: it exists to
	// discard a probe that is ALREADY IN FLIGHT, and a probe in flight is
	// precisely the state where measured is still false. Gating the bump on
	// measured meant a mode switch made before the first probe committed bumped
	// nothing -- so that probe passed its generation check and committed the
	// OLD transport's layout stamped with the NEW mode. measured=true over the
	// wrong track list, and the guard permanently satisfied: the exact failure
	// the comment above describes, reached through the one door it did not
	// close.
	e.mu.Lock()
	// "Changed" is asked of the SETTINGS, not of measuredMode. measuredMode is
	// IngestUnset until a layout is measured, so comparing against it was true
	// on EVERY reconcile before the first probe landed: each start press reset
	// probeFails and bumped sourceGen, which discarded an in-flight probe and
	// kept the give-up from ever being reached -- and a destination started
	// provisionally after the give-up was torn down by the next press. The
	// measured half is kept for a layout measured under a mode the settings no
	// longer name, which a settings write that bypassed Reconcile could cause.
	modeChanged := prev.Ingest.Mode != s.Ingest.Mode ||
		(e.measured && e.measuredMode != s.Ingest.Mode)
	if modeChanged {
		if e.measured {
			// invalidate does both halves, generation included.
			e.invalidate()
		} else {
			// Nothing measured to put back, but a probe may still be in flight
			// and it has to be told its result is stale.
			e.sourceGen++
		}
		// Both branches: the stream seen and the hold's clock belong to the OLD
		// transport. Clearing them only when a layout had been measured let an
		// expired latch survive an RTMP to SRT switch, so destinations kept
		// running provisionally before a single SRT probe.
		e.streamSeen.Store(false)
		e.slateSeen.Store(false)
		e.holdSince.Store(0)
		// The failure history belongs to the OLD transport. Without this, five
		// failed RTMP probes followed by a switch to SRT started destinations
		// provisionally on the very next reconcile, before a single SRT probe
		// had been attempted -- and the SRT path returns early without
		// replacing the ingest child, so the reset at ingest start never runs.
		e.probeFails.Store(0)
	}
	e.mu.Unlock()

	if e.ingestRefused(s) {
		return
	}

	spec := e.ingestSpec(s)
	sig := hashStrings(append([]string{string(s.Ingest.Mode)}, spec...))

	e.mu.Lock()
	cur := e.ingest
	same := cur != nil && e.ingestSig == sig
	e.mu.Unlock()
	if same {
		return
	}

	if cur != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		_ = cur.Stop(ctx)
		cancel()
	}

	proc := supervisor.New(e.log, supervisor.Spec{
		Name:        "ingest",
		Kind:        procname.KindIngest,
		Bin:         e.tools.FFmpeg,
		Args:        spec,
		Secrets:     ingestSecrets(s.Ingest.SRT, s.Ingest.RTMP, s.Ingest.Pull, e.ingestToken()),
		AutoRestart: true,
		// The ingest listener is expected to exit whenever the streamer stops,
		// so it must come back fast rather than backing off toward 30s and
		// leaving the next session waiting.
		MinBackoff: 500 * time.Millisecond,
		MaxBackoff: 5 * time.Second,
		// THE INGEST'S OWN OUTPUT RATE. #674
		//
		// The relay hub receives ~6 packets/second for 81 seconds and then
		// ~135, with consumers subscribed throughout, so it is INPUT-starved
		// rather than failing to deliver. The ingest is the only thing that
		// feeds it and it execs once for the whole run -- it is alive and
		// producing almost nothing. This is its own account of how much it has
		// written, which nothing has ever recorded.
		OnProgress: e.ingestProgressLogger(),
		OnLog:      e.onLog,
		// Each spawn is a new streamer session, which can change the decoded
		// format under every destination. See respawnStaleLevels.
		OnState: e.onUpstreamState,
		LogSink: logSink{e},
	})

	e.mu.Lock()
	// #631. This one binds nothing itself -- the listener is a Go server owned
	// by the engine -- but its child DIALS that listener, so an orphaned ingest
	// goes on feeding a relay whose engine is gone, and the next start of the
	// same source meets a publisher it did not spawn.
	if e.stopped {
		e.mu.Unlock()
		return
	}
	e.ingest = proc
	e.ingestSig = sig
	// A new ingest means the previous layout is stale. One of two places the
	// placeholder goes back into e.source (the other invalidates on an
	// ingest-mode change, above); both bump sourceGen and both clear measured.
	// probeLoop's idle branch does NEITHER on purpose -- it drops probed but
	// keeps the layout, because a layout that was measured stays measured.
	e.invalidate()
	e.streamSeen.Store(false)
	e.slateSeen.Store(false)
	e.holdSince.Store(0)
	// A new ingest gets a fresh hold. The failure count is about THIS stream,
	// so carrying it across a restart would start the next one provisionally
	// before anything had been tried.
	e.probeFails.Store(0)
	e.mu.Unlock()

	proc.Start()
	e.log.Info("ingest started", "mode", s.Ingest.Mode, "url", e.ingestURLForLog(s))
}

// stopIngestProcess tears down an FFmpeg ingest if one is running, leaving the
// engine with no ingest process at all. Used when the mode changes to SRT,
// where the listener is the manager's Go server rather than a child.
func (e *Engine) stopIngestProcess() {
	e.mu.Lock()
	cur := e.ingest
	e.ingest, e.ingestSig = nil, ""
	e.mu.Unlock()
	if cur == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	_ = cur.Stop(ctx)
	cancel()
}

func (e *Engine) ingestSpec(s db.Settings) []string {
	spec := ffmpeg.IngestSpec{
		Kind:          ffmpeg.IngestKind(s.Ingest.Mode),
		SRTPort:       s.Listeners.SRTPort,
		SRTPassphrase: s.Ingest.SRT.Passphrase,
		SRTLatencyMS:  s.Ingest.SRT.LatencyMS,
		RTMPPort:      s.Listeners.RTMPPort,
		RTMPApp:       s.Ingest.RTMP.App,
		// The token, not s.Ingest.RTMP.StreamKey. This child SUBSCRIBES to the
		// shared listener, and the path it dials has to be the same address the
		// manager registered for this source -- which is the token, because that
		// is the only per-source value that is unique, rotatable and never
		// logged. See db.RTMPSettings.StreamKey for what the old field became.
		RTMPAddress: e.ingestToken(),
		// DataDir is the confinement root for a file:// source. Without it a
		// relative path resolves against the process working directory, which
		// fails open — FFmpeg says "no such file" — rather than fails unsafe.
		PullURL:               s.Ingest.Pull.URL,
		PullDataDir:           e.cfg.DataDir,
		PullReconnectDelayMax: s.Ingest.Pull.ReconnectDelayMaxSeconds,
		PullRTSPTransport:     s.Ingest.Pull.RTSPTransport,
		RelayURL:              e.hub.InputURL(),
		CaptureTo:             e.tools.IngestCapture,
	}
	return ffmpeg.IngestArgs(spec)
}

// ingestURLForLog renders this install's ingest address for a LOG LINE.
//
// Named for what it is. It was ingestPublicURL, which read as "the URL to show
// people" -- and its single caller has always been an Info log line, so the
// name invited exactly the mistake that was in it: handing a rendering that
// carries the SRT passphrase and the whole pull URL to something that writes to
// journalctl. The API's own public rendering is ffmpeg.PublicIngestURL, reached
// from internal/api, and that one is still whole on purpose.
func (e *Engine) ingestURLForLog(s db.Settings) string {
	spec := ffmpeg.IngestSpec{
		Kind:          ffmpeg.IngestKind(s.Ingest.Mode),
		SRTPort:       s.Listeners.SRTPort,
		SRTPassphrase: s.Ingest.SRT.Passphrase,
		SRTLatencyMS:  s.Ingest.SRT.LatencyMS,
		RTMPPort:      s.Listeners.RTMPPort,
		RTMPApp:       s.Ingest.RTMP.App,
		// No RTMPAddress: the rendering deliberately shows the server half only,
		// and the token goes in OBS's separate stream-key box.
		PullURL: s.Ingest.Pull.URL,
	}
	// THE COMMENT ABOVE USED TO CLAIM MORE THAN THE CODE DID. It said "this is a
	// log line and a dashboard string, so the token stays out of it" -- true of
	// the RTMP token, which is simply not in the spec, and false of the other
	// two credentials this function hands to PublicIngestURL: the SRT passphrase
	// goes into the query, and the pull URL is returned whole. Both then reached
	// `ingest started` at Info, on every boot, in the clear.
	//
	// IngestURLForLog keeps the host and port -- which is the question a failed
	// ingest actually asks -- and drops the rest.
	return spec.IngestURLForLog("<server>")
}

// stemPlanSig folds a stem plan into the recorder's restart signature. Names
// and codecs both matter: either one changing changes a filename on disk.
func stemPlanSig(plan []recording.Stem) string {
	if len(plan) == 0 {
		return ""
	}
	parts := make([]string, 0, len(plan))
	for _, st := range plan {
		parts = append(parts, strconv.Itoa(st.Track)+":"+st.Name+":"+string(st.Codec))
	}
	return strings.Join(parts, ",")
}

// stemPlanFor decides which stems the recorder writes.
//
// The stem plan is derived from the probed track set and its roles, so all
// three belong in the signature: renaming track 2 from "track2" to "mic"
// has to move the file the next segment is written to.
//
// PROBED is the load-bearing word, and it was missing. Until the ingest has
// been probed, e.source is routing.DefaultSource() -- six placeholder tracks
// that exist so the routing editor has something to render, not a claim
// about what is arriving. Planning stems from it asks FFmpeg to
// `-map 0:a:3` on a three-track ingest, and FFmpeg treats a map that
// matches no stream as fatal:
//
//	Stream map '0:a:3' matches no streams.
//	Error parsing options for output file .../rec-%Y%m%d-%H%M%S-track4.flac
//
// The recorder then crash-loops until the probe lands and a later reconcile
// replaces the plan. On a fast machine that is over in a second and leaves
// nothing but a stray set of track-named stems; on a slow one it is a
// restart storm whose outcome depends on what finishes first. That is the
// acceptance-audio flake.
//
// The main recording is deliberately NOT gated on this. It maps `0:v` and
// `0:a` wholesale, which is correct whatever arrives, and an operator who
// switched recording on wants the programme captured from the first frame
// -- waiting for a probe would lose the opening seconds for nothing.
// stemPlanFor derives the per-track stem outputs from the ingest layout.
//
// known means e.source is a measurement rather than the placeholder, which is
// the only thing that makes PlanStems' output real. It used to be `probed`,
// which asks whether a stream is arriving right now — so an encoder going quiet
// for a few seconds emptied the plan, changed the recorder signature, and
// restarted the recorder WITHOUT stems mid-outage, then restarted it a second
// time when the probe came back. Two segment splits and a hole in the stems for
// every blip, from a layout that never actually changed.
func stemPlanFor(rec db.RecordingSettings, src routing.Source, known bool) []recording.Stem {
	if !rec.Stems || !known {
		return nil
	}
	return recording.PlanStems(src, rec.StemCodec)
}

// probeGiveUp is how many consecutive probe failures mean the layout is not
// going to be measured.
//
// probeLoop retries every 3 seconds while bytes are flowing, so this is about
// fifteen seconds of trying. Long enough that a transient failure -- a relay
// port not yet bound, a stream whose first packets are not yet decodable -- rides
// through it and destinations are never planned on a guess they did not need.
// Short enough that a genuinely broken ffprobe does not take a broadcast off air
// for the length of an event.
const probeGiveUp = 5

// The probe loop's two cadences and the bound on one attempt. Named rather than
// written inline because holdCeiling below is only correct in relation to them,
// and a relationship spelled out in three separate literals is one edit away
// from being silently false. TestTheHoldCeilingCannotPreemptTheCounter pins it.
const (
	probeFastCadence    = 3 * time.Second
	probeSlowCadence    = 30 * time.Second
	probeAttemptTimeout = 10 * time.Second
)

// holdCeiling bounds the hold in WALL-CLOCK TIME, which probeGiveUp does not.
//
// probeGiveUp counts CONSECUTIVE FAILURES, and probeLoop only probes while the
// relay is carrying data (see the `flowing` branch). A relay that alternates
// quiet and flowing -- routine in an encoder's first minute, because the
// selector leaves the primary for the slate and back -- advances the counter
// only during the flowing stretches and freezes it, unreset, during the quiet
// ones. So "after enough consecutive failures" has no bound on the clock an
// operator or a test actually measures: 5 failures need 65s of FLOW, and the
// wall-clock cost is that plus every quiet spell in between, without limit.
// That is #473: a hold outliving the acceptance suite's 90s ceiling with no
// single component being slow.
//
// WHY THIS IS NOT THE TIMEOUT THAT WAS REJECTED. reconcileOutputs argues,
// correctly, that a timeout "reintroduces the original bug on a schedule,
// because it fires just as readily while a probe is merely slow". That argument
// is about a timeout REPLACING the counter. This one is strictly weaker: it sits
// ABOVE the counter's own worst case on a flowing stream
//
//	probeGiveUp * (probeAttemptTimeout + probeFastCadence) = 5 * 13s = 65s
//
// so on any stream where probes actually run back to back the counter reaches
// five first and this never fires. It bites only where the counter is blind --
// when probes are not being attempted at all -- which is exactly the case a
// consecutive-failure count cannot see.
//
// Below the suite's 90s ceiling on purpose, so the exit is observable rather
// than racing the thing measuring it.
const holdCeiling = 75 * time.Second

// probeUnmeasurable reports that probing has failed enough times in a row to
// stop waiting for it.
func (e *Engine) probeUnmeasurable() bool {
	return e.probeFails.Load() >= probeGiveUp
}

// holdBegan starts the hold's clock, and leaves it alone if it is already
// running. Restamping on every reconcile would reset the ceiling on each pass
// and it could never be reached -- the same shape as the give-up counter reset
// that made probeGiveUp unreachable (#469).
func (e *Engine) holdBegan(now time.Time) {
	e.holdSince.CompareAndSwap(0, now.UnixNano())
}

// holdExpired reports that the current hold has outlasted holdCeiling. False
// when nothing is held, so a fresh engine never starts destinations on a guess.
func (e *Engine) holdExpired(now time.Time) bool {
	since := e.holdSince.Load()
	if since == 0 {
		return false
	}
	return now.Sub(time.Unix(0, since)) >= holdCeiling
}

// feedKind is what a tick of feedWatch saw.
type feedKind int

const (
	feedNone feedKind = iota
	// feedSlate is bytes on the selector's output (the slate or playlist
	// behind it) while neither ingest was receiving.
	feedSlate
	// feedIngest is bytes on the primary or the backup ingest hub: an
	// encoder is really connected.
	feedIngest
)

// feedWatch notices that a feed is reaching the engine. The layout probe reads
// e.hub, the PRIMARY ingest hub (probeOnce subscribes to it and probeLoop's
// "flowing" is its RxBytes), never the selector's output, so it can measure
// neither the backup nor the slate. A backup-only or slate-only go-live
// therefore never reaches the probe's give-up, and only the hold's ceiling can
// release it: the ceiling has to start on those feeds, or destinations are held
// forever.
//
// But the slate plays from boot on a source that has one, and counting it
// unconditionally started the 75s clock before any encoder connected, so the
// first start went out provisionally and restarted when the probe landed. So
// the primary and the backup always count (a real encoder), and the selector's
// output counts only while neither of them is receiving. When an ingest then
// arrives, noteStreamSeen restarts a clock the slate began.
type feedWatch struct {
	e    *Engine
	last map[*relay.Hub]uint64
	// gen is the sourceGen the baselines belong to.
	gen uint64
}

func newFeedWatch(e *Engine) *feedWatch {
	w := &feedWatch{e: e, last: map[*relay.Hub]uint64{}}
	e.mu.RLock()
	w.gen = e.sourceGen
	e.mu.RUnlock()
	w.advanced(w.gen) // baseline: bytes already counted are not a new stream
	return w
}

// advanced reports what carried bytes since the last call. Counters are per
// hub, so a hub that replaces another (a new backup listener) starts from its
// own baseline instead of reading as a jump.
//
// gen is the sourceGen the caller read BEFORE this call. When it differs from
// the generation the baselines were taken under, the ingest changed (a mode
// switch or a restart): bytes since the last tick may be the OLD ingest's last
// gasp, so the baselines are dropped and this tick only takes new ones.
func (w *feedWatch) advanced(gen uint64) feedKind {
	if gen != w.gen {
		clear(w.last)
		w.gen = gen
	}
	ingest := []*relay.Hub{w.e.hub, w.e.backupHub()}
	down := w.e.downstreamHub()
	seen := make(map[*relay.Hub]struct{}, 3)
	ingestMoved, downMoved, receiving := false, false, false
	visit := func(h *relay.Hub, isIngest bool) {
		if _, dup := seen[h]; h == nil || dup {
			return
		}
		seen[h] = struct{}{}
		rx := h.RxBytes()
		prev, ok := w.last[h]
		moved := ok && rx > prev
		w.last[h] = rx
		if isIngest {
			ingestMoved = ingestMoved || moved
			receiving = receiving || h.Stats().ReceivingSec > 0
		} else {
			downMoved = downMoved || moved
		}
	}
	for _, h := range ingest {
		visit(h, true)
	}
	visit(down, false)
	w.forgetUnseen(seen)
	return feedFromMovement(ingestMoved, downMoved, receiving)
}

// forgetUnseen drops the hubs that were not sampled this round, so w.last
// holds only the hubs still in use.
func (w *feedWatch) forgetUnseen(seen map[*relay.Hub]struct{}) {
	for h := range w.last {
		if _, ok := seen[h]; !ok {
			delete(w.last, h)
		}
	}
}

// feedFromMovement is what the sampled movement says the feed is: ingest bytes
// moving is the ingest feed; downstream moving with nothing received is a slate.
func feedFromMovement(ingestMoved, downMoved, receiving bool) feedKind {
	switch {
	case ingestMoved:
		return feedIngest
	case downMoved && !receiving:
		return feedSlate
	}
	return feedNone
}

// noteStreamSeen records that a feed has been seen and starts the hold's clock
// if destinations are waiting on an unmeasured layout. gen is the sourceGen
// snapshotted before the bytes were read: under e.mu, the same lock
// reconcileIngest clears the flag under, so a tick that began on the old ingest
// cannot set the flag just after the new one cleared it.
//
// The clock starts here only while a hold is active; with no destination
// waiting there is nothing to time, and reconcileOutputs starts it when one is.
// A clock the slate started is restarted when a real ingest first delivers, so
// the wait is measured from the encoder, unless it already ran out: an expiry
// stays expired.
func (e *Engine) noteStreamSeen(gen uint64, kind feedKind) {
	if kind == feedNone {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sourceGen != gen {
		return
	}
	now := time.Now()
	if kind == feedIngest {
		if e.slateSeen.Swap(false) && !e.holdExpired(now) {
			e.holdSince.Store(0)
		}
	} else if !e.streamSeen.Load() {
		e.slateSeen.Store(true)
	}
	e.streamSeen.Store(true)
	hold, _ := e.destHold.Load().(*HoldStatus)
	if !e.measured && hold != nil {
		e.holdBegan(now)
	}
}

// reconcileAfterHoldExpiry re-plans once the hold's ceiling has run out, so the
// destinations it was holding go out without waiting for an unrelated reconcile.
func (e *Engine) reconcileAfterHoldExpiry() {
	e.mu.RLock()
	measured := e.measured
	e.mu.RUnlock()
	if measured {
		return
	}
	// Nothing held means nothing is being released, so there is nothing to say.
	if hold, _ := e.destHold.Load().(*HoldStatus); hold != nil {
		e.log.Warn("the ingest layout is still unknown after the hold ceiling; starting destinations provisionally",
			"ceiling", holdCeiling.String())
	}
	settings := e.Settings()
	e.reconcileMu.Lock()
	err := e.reconcileDownstream(settings)
	e.reconcileMu.Unlock()
	if err != nil {
		e.log.Warn("hold ceiling reached but the outputs could not be reconciled; the next reconcile will", "err", err)
	}
	e.publishStatus()
}

// ingestRefused reports whether the settings start no ingest child. When they
// do not, any ingest that is running is stopped first. A refusal is an answer,
// not an error: the reconcile just starts nothing.
func (e *Engine) ingestRefused(s db.Settings) bool {
	// RTMP IS NOT THE SAME CASE, even though it now has a one-port Go listener
	// too. srtserver hands datagrams straight to a Sink, so an SRT source needs
	// no child at all; rtmpserver has no Sink and re-publishes to subscribers,
	// so an RTMP source still needs a child -- one that DIALS the listener on
	// loopback instead of binding 1935. Extending this early return to RTMP
	// would leave the programme with a publisher and nobody reading it.
	if s.Ingest.Mode == db.IngestSRT {
		e.stopIngestProcess()
		return true
	}

	// Nothing chosen yet. A fresh install does not pick an ingest on the
	// operator's behalf (see db.IngestUnset), so there is nothing to listen
	// with until they do — and spawning FFmpeg with an empty Kind would build a
	// command with no input and crash-loop against it.
	if s.Ingest.Mode == db.IngestUnset {
		e.stopIngestProcess()
		return true
	}

	// An RTMP source with no token has no address, and the child must not be
	// spawned without one. `rtmp://127.0.0.1:1935/live/` resolves — StreamKey
	// falls back to the whole path when there is no second segment — so the
	// subscriber would silently attach to the stream key "live" and receive
	// whatever any publisher happened to send there. Reachable only through
	// effectiveSettings' fail-open path, where the source row went missing
	// mid-reconcile, which is exactly when quietly crossing two programmes
	// would be hardest to notice.
	if s.Ingest.Mode == db.IngestRTMP && e.ingestToken() == "" {
		e.log.Error("rtmp ingest not started: the source has no publish token, so it has no address",
			"source", e.sourceID)
		e.stopIngestProcess()
		return true
	}

	// #255: the INHERITED pull source, re-examined here because the save-time
	// gate cannot see one configured before it existed. Only a REFUSAL stops an
	// ingest; an upload merely stored unchecked keeps streaming and is reported
	// on the card. pullUploadRefusal carries the argument for the split, and it
	// is the file to read before folding the two states back together.
	//
	// Above the signature comparison on purpose: a source already running on a
	// refused upload has an unchanged signature, so a check placed below would
	// take the `same` early return and never fire for the one case this exists
	// for -- the one nothing re-examines.
	if s.Ingest.Mode == db.IngestPull {
		if refusal := e.pullUploadRefusal("this source", s.Ingest.Pull.URL); refusal != "" {
			e.log.Error("pull ingest not started: "+refusal, "source", e.sourceID)
			e.noteReload("ingest", "ingest", reloadStop, refusal)
			e.stopIngestProcess()
			return true
		}
	}
	return false
}

// recorderOffReason says why the recorder is not running while recording is not
// allowed: the setting is off, or the free-space guard is holding it.
func recorderOffReason(s db.Settings) string {
	why := "recording turned off"
	if s.Recording.Enabled {
		why = "stopped by the free-space guard: the recordings volume is nearly full"
	}
	return why
}

// recorderArgs is the recorder's FFmpeg command: the master recording, and with
// a stem plan, one file per stem as well.
func (e *Engine) recorderArgs(s db.Settings, rs ffmpeg.RecorderSpec, pattern string, plan []recording.Stem) []string {
	args := ffmpeg.RecorderArgs(rs)
	if len(plan) > 0 {
		// Fail open: a stems directory that cannot be made costs the stems, not
		// the archive. Losing the master because a subdirectory was unwritable
		// would be the worse trade by a wide margin.
		if err := recording.EnsureStemsDir(e.cfg.RecordingsDir()); err != nil {
			e.log.Error("stems: cannot create directory; recording master only", "err", err)
		} else {
			args = ffmpeg.StemRecorderArgs(ffmpeg.StemRecorderSpec{
				RecorderSpec: rs,
				Codec:        s.Recording.StemCodec,
				Stems:        recording.StemSpecs(e.cfg.RecordingsDir(), pattern, plan),
			})
		}
	}
	return args
}

func (e *Engine) reconcileRecorder(s db.Settings) {
	e.mu.RLock()
	cur := e.recorder
	// Read here rather than through e.Source(): that takes the same RLock, and
	// this function holds it again further down.
	src := e.source
	// The recorder reads e.hub — the INGEST relay, not the downstream one — so
	// the layout that matters is the ingest's own, and the silence tier never
	// stands in for it here. measured is what says e.source holds one.
	measured := e.measured
	e.mu.RUnlock()
	src = e.annotate(src)

	// The free-space guard has the last word: recording into a volume that is
	// about to fill takes the database and the preview down with it.
	if !s.Recording.Enabled || !e.recman.RecordingAllowed() {
		if cur != nil {
			e.stopAux(auxRecorder)
			e.streamRecording(false, recorderOffReason(s))
		}
		return
	}
	plan := stemPlanFor(s.Recording, src, measured)
	sig := strconv.Itoa(s.Recording.SegmentSeconds) + "|" +
		strconv.FormatBool(s.Recording.Stems) + "|" + string(s.Recording.StemCodec) + "|" +
		stemPlanSig(plan)
	if cur != nil && e.recorderSig == sig {
		return
	}
	if cur != nil {
		e.stopAux(auxRecorder)
		e.streamRecording(false, "stopped to apply changed recording settings")
	}

	if err := os.MkdirAll(e.cfg.RecordingsDir(), 0o755); err != nil {
		e.log.Error("cannot create recordings directory", "err", err)
		return
	}
	port, err := e.allocPort()
	if err != nil {
		e.log.Error("recorder: no relay port", "err", err)
		return
	}
	url, err := e.hub.Subscribe(recorderSubName, port)
	if err != nil {
		// #711. Same release-and-bail as the port refusal above. An occupied
		// name means another consumer is reading under it, and taking it would
		// leave that one running and receiving nothing.
		e.releasePort(port)
		e.log.Error("recorder: relay subscription refused", "err", err)
		return
	}

	// The programme rides in the name, because the directory is shared and
	// the name is what every engine's scan attributes the file by.
	pattern := recording.SegmentPattern(e.cfg.RecordingsDir(), e.sourceID)
	rs := ffmpeg.RecorderSpec{
		RelayURL:       url,
		OutputPattern:  pattern,
		SegmentSeconds: s.Recording.SegmentSeconds,
	}
	args := e.recorderArgs(s, rs, pattern, plan)

	// The consumer the wake exists for: stopped after the publisher has gone --
	// the ingest ending, recording.enabled=false, `docker stop` on an idle
	// server -- it used to be SIGKILLed with its last segment unfinalised. See
	// relay.Hub.Wake.
	proc := e.newRelayConsumer(relayConsumer{
		name: recorderSubName, sub: recorderSubName, kind: procname.KindRecorder, hub: e.hub, args: args,
	})

	e.mu.Lock()
	// Shutdown may have run since the checks above: the free-space guard calls
	// this from the recording loop, which Stop waits on rather than precedes.
	// Publishing the process under the same lock Stop uses to collect them is
	// what keeps a late start from becoming an orphan.
	if e.stopped {
		e.mu.Unlock()
		e.hub.Unsubscribe(recorderSubName)
		e.releasePort(port)
		return
	}
	e.recorder = proc
	e.recorderPort = port
	e.recorderSig = sig
	e.mu.Unlock()
	proc.Start()
	// THE REAL START POINT, not the setting: recording.enabled=true with the
	// free-space guard holding, or with no relay port, never reaches here, and
	// nothing was recorded. A restart for new settings (a stems change) is a
	// stop above and a start here, and is announced as both.
	why := "started"
	if cur != nil {
		why = "restarted to apply changed recording settings"
	}
	e.streamRecording(true, why)
}

// reconcilePreview applies settings changes to the preview encoder, but never
// conjures one out of nothing: the preview is demand-driven from
// PreviewRequested. Reconcile only stops an encoder that settings have
// disabled, and restarts one that is being watched with stale arguments.
func (e *Engine) reconcilePreview(s db.Settings) {
	e.previewMu.Lock()
	defer e.previewMu.Unlock()

	e.mu.RLock()
	cur, sig, seen := e.preview, e.previewSig, e.previewSeen
	e.mu.RUnlock()

	if !s.Preview.Enabled {
		if cur != nil {
			e.stopPreviewLocked()
		}
		return
	}

	want := previewSig(s)
	// The hub is compared by IDENTITY, not by a label for it. A selector rebuilt
	// with an equivalent spec produces the same label and a different object, and
	// a preview left subscribed to the old one receives nothing while reporting
	// itself healthy.
	e.mu.RLock()
	joined := e.previewHub
	e.mu.RUnlock()
	sameHub := cur == nil || joined == e.downstreamHub()
	if cur != nil && sig == want && sameHub {
		return
	}
	if cur != nil {
		e.stopPreviewLocked()
	}
	// Restart only for a viewer who is still there. With nobody watching, the
	// next playlist request picks the new arguments up anyway.
	if !previewIdle(s, seen, time.Now()) {
		e.startPreviewLocked(s)
	}
}

// PreviewRequested records a client asking for the HLS playlist, and starts the
// encoder if it is down.
//
// The preview is the only video re-encode polyemesis performs, so it runs only
// while someone is watching instead of for the whole session. A player polls
// the playlist every segment, and that poll is the liveness signal previewLoop
// uses to decide when to shut the encoder down again.
//
// The first request after an idle stop is answered 404, because ffmpeg has not
// written the playlist yet. That is expected: hls.js retries a failed manifest
// load, so the player recovers on its own once the first segment lands, a
// second or two later.
func (e *Engine) PreviewRequested() {
	e.requireEngine("PreviewRequested")
	now := time.Now()

	e.mu.Lock()
	s, stopped := e.settings, e.stopped
	running := e.preview != nil
	last := e.previewAt
	e.previewSeen = now
	e.mu.Unlock()

	if stopped || running || !s.Preview.Enabled {
		return
	}
	if !last.IsZero() && now.Sub(last) < previewStartDebounce {
		return
	}

	e.previewMu.Lock()
	e.mu.RLock()
	running = e.preview != nil
	e.mu.RUnlock()
	if !running {
		e.startPreviewLocked(s)
	}
	e.previewMu.Unlock()

	if !running {
		e.publishStatus()
	}
}

// previewLoop stops the encoder once the playlist has gone unrequested for the
// configured idle period.
func (e *Engine) previewLoop(ctx context.Context) {
	tick := time.NewTicker(previewSweep)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.sweepPreview(time.Now())
		}
	}
}

func (e *Engine) sweepPreview(now time.Time) {
	e.mu.RLock()
	s, seen := e.settings, e.previewSeen
	running := e.preview != nil
	e.mu.RUnlock()

	// A DRY HUB STOPS IT WITHOUT WAITING OUT THE IDLE WINDOW. Idle means "nobody
	// is watching"; dry means "there is nothing to watch". Waiting the full idle
	// window for the second one keeps an encoder alive on a stream that ended,
	// which is most of what made the panel flap.
	dry := !e.previewFlowing(now)
	if !running || (!dry && !previewIdle(s, seen, now)) {
		return
	}

	e.previewMu.Lock()
	// A request may have landed while we were taking the lock, and that client
	// is now watching an encoder we were about to kill.
	e.mu.RLock()
	seen = e.previewSeen
	running = e.preview != nil
	e.mu.RUnlock()
	// RE-READ UNDER THE LOCK. The first sample was taken before previewMu, and a
	// selector swap in between can retire the hub it looked at while the one now
	// downstream is carrying a stream -- stopping on the stale answer would kill
	// an encoder somebody is watching.
	dry = !e.previewFlowing(now)
	stop := running && (dry || previewIdle(s, seen, now))
	if stop {
		e.stopPreviewLocked()
	}
	e.previewMu.Unlock()

	if stop {
		if dry {
			e.log.Info("preview stopped; nothing on air to encode")
		} else {
			e.log.Info("preview idle; encoder stopped", "after", previewIdleWindow(s))
		}
		e.publishStatus()
	}
}

// OutputLive reports whether anything is reaching this programme's destinations
// -- the operator's encoder, a backup, the slate, or a playlist.
//
// DIFFERENT FROM IngestLive, and the difference is the whole point. IngestLive
// asks whether the operator's own encoder is arriving; this asks whether
// ANYTHING is going out. During a failover they disagree, and that disagreement
// is what lets a preview show the slate while saying the input is gone, rather
// than blanking the picture of the thing currently being broadcast.
// REFUSES A NIL RECEIVER, exactly as IngestLive does. A nil engine is an install
// with no source, and there is no pipeline to report on: answering false would
// invent a fact about a programme that does not exist. Every caller reaches this
// through Manager.Engines(), which yields real engines.
func (e *Engine) OutputLive() bool {
	e.requireEngine("OutputLive")
	return e.previewFlowing(time.Now())
}

// previewFlowing reports whether the hub the preview would read has carried
// anything RECENTLY.
//
// A byte DELTA, not a total. relay.Hub.RxBytes() only ever grows, so a hub that
// has gone silent still answers a `> 0` test for the rest of the process's life
// -- which is the shape of gate that looks right and does nothing.
//
// It is the same predicate probeLoop, the alert sweep and the selector's
// liveness sweep already use, and for the reason probeLoop states: an SRT or
// RTMP listener sits in "running" for as long as it waits for a publisher, so
// process state answers the wrong question.
//
// Sampled on call rather than by a ticker of its own. Both callers are frequent
// -- a watching player polls the playlist every few seconds and sweepPreview
// runs every previewSweep -- so the series is dense enough without another
// goroutine.
func (e *Engine) previewFlowing(now time.Time) bool {
	h := e.downstreamHub()
	if h == nil {
		return false
	}
	rx := h.RxBytes()
	e.mu.Lock()
	switch {
	case h != e.previewRxHub:
		// A NEW HUB IS NOT DELIVERY. A selector coming up or going down replaces
		// the hub, and the replacement starts at zero -- which differs from the
		// old one's total and would otherwise stamp "flowing" and start an
		// encoder against silence for the whole grace period. Adopt the new
		// baseline and wait to SEE it advance.
		e.previewRxHub, e.previewRxBytes, e.previewRxAt = h, rx, time.Time{}
	case rx != e.previewRxBytes:
		e.previewRxBytes, e.previewRxAt = rx, now
	}
	at := e.previewRxAt
	e.mu.Unlock()
	// Zero until the first advance is observed, which is the honest answer on an
	// install where nothing has ever published.
	return !at.IsZero() && now.Sub(at) < previewFlowGrace
}

// startPreviewLocked spawns the encoder. The caller must hold previewMu.
func (e *Engine) startPreviewLocked(s db.Settings) {
	e.mu.Lock()
	stopped := e.stopped
	// Recorded even when the start below fails, so a failing start backs off
	// rather than being retried on every poll.
	e.previewAt = time.Now()
	e.mu.Unlock()
	if stopped {
		return
	}

	// NOTHING ON AIR, NOTHING TO PREVIEW.
	//
	// The encoder used to start on any playlist poll. With the relay quiet its
	// ffmpeg does not fail and does not exit -- it BLOCKS in avformat_open_input
	// on a UDP socket that has no EOF, the supervisor has no stall watchdog, so
	// it sits "running" for ever, writes no playlist, and every poll 404s while
	// a libx264 process holds a port. That is the flapping an operator sees on
	// the pipeline panel, and the wasted encoder behind it.
	//
	// Placed HERE rather than in PreviewRequested so both callers inherit it --
	// reconcilePreview restarts through this path too. A refused start costs
	// nothing: PreviewRequested still records the request, so the moment bytes
	// appear the next poll starts the encoder.
	if !e.previewFlowing(time.Now()) {
		return
	}

	dir := e.cfg.HLSDirFor(e.sourceID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.log.Error("cannot create hls directory", "err", err)
		return
	}
	// Old segments from a previous session would otherwise be served to the
	// player before the new ones appear.
	clearDir(dir)

	port, err := e.allocPort()
	if err != nil {
		e.log.Error("preview: no relay port", "err", err)
		return
	}
	// THE HUB THAT IS ACTUALLY ON AIR, not the raw primary ingest.
	//
	// Every other consumer -- meters, clips, captions, destinations -- reads
	// downstreamHub(); the preview read e.hub directly, so it saw only the
	// primary encoder. During a failover the destinations rode the slate or the
	// backup and the OPERATOR'S PREVIEW SHOWED NOTHING, which is the moment a
	// preview is worth most.
	//
	// The hub itself is remembered rather than a label for it: a label is not
	// identity, and a selector rebuilt with an equivalent spec would compare
	// equal while being a different object to unsubscribe from.
	if e.beforeHubRead != nil {
		e.beforeHubRead()
	}
	hub := e.downstreamHub()
	if hub == nil {
		// THE PORT GOES BACK, for symmetry rather than for a reproduction.
		//
		// Every other return below the allocation above releases it -- the
		// subscribe failure, the stopped re-check before the publish -- and this
		// one did not. A return that keeps a port while its siblings give theirs
		// up is a bug whether or not anything reaches it today.
		//
		// REACHABILITY IS NARROW AND IS NOT CLAIMED TO BE THE WINDOWS FAILURE.
		// previewFlowing, called a few lines above, itself returns false when
		// downstreamHub() is nil -- so getting here needs the hub to disappear
		// BETWEEN that call and this one, which a failover can do and a
		// single-threaded test cannot. An attempt to pin it with a test that
		// nils the hub up front was deleted: previewFlowing refuses first, so the
		// test never allocated a port and passed against the unfixed code too.
		//
		// windows-latest failed TestAPreviewStartThatPublishesIntoAShutdown
		// StartsNothing on exactly this assertion ("a publish that refuses must
		// give the port back") and that failure remains UNEXPLAINED. Every path
		// in that test's route releases, so this fix is not known to be its
		// cause. It is here because it is right, not because it was measured.
		e.releasePort(port)
		return
	}
	e.mu.Lock()
	e.previewHub = hub
	e.mu.Unlock()
	url, err := hub.Subscribe(previewSubName, port)
	if err != nil {
		// #711. previewHub is cleared with it, or a later sweep unsubscribes a
		// name this preview never took -- cutting off whoever actually holds it.
		e.mu.Lock()
		e.previewHub = nil
		e.mu.Unlock()
		e.releasePort(port)
		e.log.Error("preview: relay subscription refused", "err", err)
		return
	}

	args := ffmpeg.PreviewArgs(ffmpeg.PreviewSpec{
		RelayURL:       url,
		OutputDir:      dir,
		SegmentSeconds: s.Preview.SegmentSeconds,
		Height:         s.Preview.VideoHeight,
		VideoKbps:      s.Preview.VideoKbps,
	})

	proc := e.newRelayConsumer(relayConsumer{
		name: previewSubName, sub: previewSubName, kind: procname.KindPreview, hub: hub, args: args,
	})

	if e.beforePublish != nil {
		e.beforePublish()
	}
	e.mu.Lock()
	// #631, and re-checked HERE rather than trusting the read at the top of this
	// function. That one happens before a mkdir, a port allocation and a hub
	// subscribe, and drops e.mu in between -- so it answers whether the engine
	// was running when the request arrived, not whether it is running now. The
	// preview is started on demand from a request handler, which is the path
	// least synchronised with a shutdown of any of them.
	if e.stopped {
		e.mu.Unlock()
		hub.Unsubscribe(previewSubName)
		e.releasePort(port)
		return
	}
	e.preview = proc
	e.previewPort = port
	e.previewSig = previewSig(s)
	e.mu.Unlock()
	proc.Start()
	e.log.Info("preview started on demand", "height", s.Preview.VideoHeight)
}

// stopPreviewLocked tears the encoder down. The caller must hold previewMu.
func (e *Engine) stopPreviewLocked() {
	e.stopAux(auxPreview)
	// The playlist left behind would be served to the next viewer, pointing at
	// segments the next start is about to delete. Scoped to THIS source: while
	// it cleared the shared directory, an engine tearing down took the live
	// playlist of whichever engine had since become the default with it.
	clearDir(e.cfg.HLSDirFor(e.sourceID))
}

// previewSig hashes the arguments a running encoder was built with. The idle
// timeout is deliberately absent: changing it must not cycle a live preview.
func previewSig(s db.Settings) string {
	return fmt.Sprintf("%d/%d/%d", s.Preview.SegmentSeconds, s.Preview.VideoHeight, s.Preview.VideoKbps)
}

func previewIdleWindow(s db.Settings) time.Duration {
	if s.Preview.IdleTimeoutSeconds <= 0 {
		return previewIdleDefault
	}
	return time.Duration(s.Preview.IdleTimeoutSeconds) * time.Second
}

// previewIdle reports whether the last playlist request is old enough that the
// encoder should not be running. The window is what stops a page reload, which
// pauses polling for a moment, from cycling ffmpeg.
func previewIdle(s db.Settings, seen, now time.Time) bool {
	return now.Sub(seen) >= previewIdleWindow(s)
}

// applyMeterInterval publishes a changed metering throttle to the sidecar that
// is already running.
//
// Called before every early return in reconcileMeters, deliberately: a change
// made while the meters are down (no probe yet, or metering switched off) has
// to survive until they come back, or the operator has to make it twice.
func (e *Engine) applyMeterInterval(m db.MeterSettings) {
	e.meterInterval.Store(int64(time.Duration(m.IntervalMS) * time.Millisecond))
	e.noteReload("meters", "meters", AppliedLive, "metering interval applied without a respawn")
}

// meterThrottle rate-limits metering frames on their way to the WebSocket.
//
// It holds the ENGINE rather than a Duration. That is the whole point: astats
// prints far faster than any UI can draw, so the frames have to be shed, but
// the rate at which they are shed is an operator setting that must not require
// respawning the sidecar to change. A captured Duration is what made
// meters.intervalMs a setting that stored and did nothing.
type meterThrottle struct {
	e    *Engine
	last time.Time
}

func (t *meterThrottle) allow(now time.Time) bool {
	if now.Sub(t.last) < time.Duration(t.e.meterInterval.Load()) {
		return false
	}
	t.last = now
	return true
}

// reconcileMeters restarts the metering sidecar whenever the ingest's track
// layout changes, because the merged channel numbering it parses depends on
// the exact per-track channel counts.
func (e *Engine) reconcileMeters(s db.Settings) {
	// Before every early return below. See applyMeterInterval.
	e.applyMeterInterval(s.Meters)

	e.mu.RLock()
	cur := e.meters
	e.mu.RUnlock()
	// The layout the meters will actually see, which is the synthetic one when
	// the silence tier is running — a meter built from a zero-track probe would
	// parse nothing while the destinations downstream carry a track.
	//
	// `known` is what stops a meter being built from the placeholder layout.
	// The zero-track check below cannot catch that: DefaultSource() has SIX
	// tracks, so an unprobed engine sails past it and compiles
	// `[0:a:0]...[0:a:5]amerge=inputs=6` against a three-track ingest. FFmpeg
	// reports "Stream specifier ':a:3' ... matches no streams" and exits, and
	// the meters crash-loop until the probe lands -- burning CPU on the
	// smallest machines, which are the ones least able to spare it.
	src, known := e.effectiveSourceKnown()

	if !s.Meters.Enabled || len(src.Tracks) == 0 || !known {
		if cur != nil {
			e.stopAux(auxMeters)
		}
		return
	}

	channels := make([]int, len(src.Tracks))
	for i, t := range src.Tracks {
		channels[i] = t.Channels
	}
	// The hub identity rides in the signature, not just the channel counts. A
	// one-stereo-track ingest and a synthesised silent track are both "[2]", so
	// without this the meters would keep a subscription on a silence hub that
	// has closed the moment the ingest gained a real track.
	sig := hashStrings([]string{fmt.Sprint(channels), e.sourceLabel()})
	if cur != nil && e.metersSig == sig {
		return
	}
	if cur != nil {
		e.stopAux(auxMeters)
	}

	port, err := e.allocPort()
	if err != nil {
		e.log.Error("meters: no relay port", "err", err)
		return
	}
	meterHub := e.downstreamHub()
	url, err := meterHub.Subscribe(metersSubName, port)
	if err != nil {
		e.releasePort(port)
		e.log.Error("meters: relay subscription refused", "err", err)
		return
	}

	args := ffmpeg.MetersArgs(ffmpeg.MetersSpec{RelayURL: url, TrackChannels: channels})

	// astats prints far faster than any UI can draw; throttle here rather than
	// flooding every WebSocket client with 50 frames a second. The rate is read
	// per frame from the engine, so lowering it applies to this sidecar without
	// respawning it.
	proc := e.newMeterConsumer(relayConsumer{
		name: metersSubName, sub: metersSubName, kind: procname.KindMeters, hub: meterHub, args: args,
	}, func(r io.Reader, noteMedia func()) error {
		th := &meterThrottle{e: e}
		return ffmpeg.ParseLevels(r, channels, func(l ffmpeg.Levels) {
			noteMedia()
			now := time.Now()
			if !th.allow(now) {
				return
			}
			e.mu.Lock()
			e.levels = l
			e.levelsAt = now
			frame := LevelsFrame{Levels: l, Source: ProgrammeRef{ID: e.sourceID, Name: e.sourceName}}
			e.mu.Unlock()
			e.bus.Publish(events.TypeLevels, frame)
		})
	})

	e.mu.Lock()
	// #631. Shutdown may have run since the checks above: Stop waits on the
	// probe loop rather than preceding it, and probeLoop's settle path reaches
	// here directly. Stop collects e.meters under this same lock, so a publish
	// that lands after it has collected is a child NOTHING will ever signal --
	// absent from every map, every status page and every log line, and present
	// only in the process table with its ppid pointing at the live server.
	// Same guard, same reason, as reconcileRecorder's.
	if e.stopped {
		e.mu.Unlock()
		meterHub.Unsubscribe(metersSubName)
		e.releasePort(port)
		return
	}
	e.meters = proc
	e.metersPort = port
	e.metersSig = sig
	e.metersHub = meterHub
	e.mu.Unlock()
	proc.Start()
}

// advanceHoldClock runs the hold's clock for one pass. The clock runs only while
// a stream has been seen, and an expiry stays latched until a layout is measured.
func (e *Engine) advanceHoldClock(holdDests, unmeasurable bool, now time.Time) {
	switch {
	case holdDests && e.streamSeen.Load():
		e.holdBegan(now)
	case holdDests:
		e.holdSince.Store(0)
	case unmeasurable:
		// Latched: do not clear, or the next pass flips back to holding.
	default:
		e.holdSince.Store(0)
	}
}

// holdStatusFor is the status published while destinations are held, and nil
// when they are not.
//
// Worded for an operator watching a dashboard, not for the person who wrote the
// hold. "A routing graph compiled against the placeholder would map tracks that
// may not exist" is the true reason and belongs in reconcileOutputs' comment,
// where it already is; on a card it reads as a fault report about track
// mapping, which is not what is happening. What the operator needs is that this
// is a normal, transient, pre-stream state and nothing is wrong.
func holdStatusFor(holdDests bool) *HoldStatus {
	if !holdDests {
		return nil
	}
	return &HoldStatus{
		Code: "awaiting-ingest-probe",
		Reason: "Waiting for the first look at the incoming stream. " +
			"Destinations start once its audio and video tracks are known.",
	}
}

// announceHold puts the reason destinations are held, or cannot be measured, on
// the reload notes.
func (e *Engine) announceHold(holdDests, unmeasurable bool) {
	switch {
	case holdDests:
		e.noteReload("destinations", "all", AppliedRestart,
			"held: the ingest layout has not been probed yet, and a routing graph "+
				"compiled against the placeholder would map tracks that may not exist")
	case unmeasurable:
		e.noteReload("destinations", "all", AppliedRestart,
			"the ingest layout cannot be measured, so each track is downmixed by "+
				"FFmpeg at runtime rather than by its profile's matrix")
	}
}

// renditionsByID indexes renditions by their id.
func renditionsByID(rows []*db.Rendition) map[int64]*db.Rendition {
	byID := make(map[int64]*db.Rendition, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	return byID
}

// reconcileOutputs brings the shared encodes and the destinations that consume
// them into line with the database.
//
// The order is the load-bearing part, and it is why this is one function rather
// than two: a destination whose rendition has not started yet, or whose hub has
// just been closed, spins on a dead relay. So destinations come down before the
// renditions they read and go back up after them.
func (e *Engine) reconcileOutputs() error {
	destRows, err := e.store.ListDestinationsBySource(e.sourceID)
	if err != nil {
		return err
	}
	rendRows, err := e.store.ListRenditionsBySource(e.sourceID)
	if err != nil {
		return err
	}
	// The ref count, straight from the database: a rendition nothing enabled
	// selects is absent, and absent means "must not be burning CPU".
	//
	// SCOPED, like the listing on the line above it. Counting every programme's
	// destinations meant a destination on ANOTHER programme kept this engine's
	// encode alive -- a tier nothing here consumes, burning a core for the life
	// of the broadcast, while the status card (correctly scoped) reported zero
	// consumers on a process that was plainly running. Two screens disagreeing
	// about the same rendition, and the one telling the truth looked wrong.
	counts, err := e.store.CountEnabledDestinationsByRenditionForSource(e.sourceID)
	if err != nil {
		return err
	}
	// Playout variants are rendition consumers too, and they are the only ones
	// the database cannot count: they live in settings, not in a table with a
	// rendition_id. Folded in BEFORE wantedRenditions, so a tier that only
	// playout reads still earns its encode instead of being torn down under a
	// variant that is serving viewers off it.
	settings := e.Settings()
	for id, n := range playout.RenditionRefs(settings.Playout) {
		counts[id] += n
	}

	e.mu.RLock()
	src := e.source
	measured := e.measured
	fps := probedFPS(e.videoInfo)
	e.mu.RUnlock()

	// Decided before anything is planned, because between them they settle both
	// the layout every routing graph is compiled against and the hub every
	// consumer reads.
	selSig := wantSelector(settings)
	silenceSig := e.holdSilence(e.wantSilence(settings))
	if silenceSig != "" {
		src = synthTrack()
	}
	// Roles are attached last, after the layout is settled, so that whichever
	// tier is standing in for the ingest the graphs are compiled against the
	// same annotated source the routing editor is showing.
	if anns := settings.Ingest.Annotations; len(anns) > 0 {
		src = src.WithAnnotations(anns)
	}
	// What every consumer folds into its restart hash. With the selector
	// running this is CONSTANT, which is the entire point: the source behind it
	// can change all night without moving a single destination's signature.
	srcSig := upstreamSig(selSig, silenceSig)

	wantRends := wantedRenditions(rendRows, counts, func(r *db.Rendition) string {
		return renditionSig(r, fps, srcSig, e.cfg.DataDir)
	})
	e.mu.RLock()
	haveRends := make(map[int64]string, len(e.rends))
	for id, r := range e.rends {
		// A rendition that failed to start carries an empty spec, so it never
		// matches a wanted one and is retried on the next reconcile.
		haveRends[id] = r.spec
	}
	e.mu.RUnlock()
	startRends, stopRends := diffRenditions(wantRends, haveRends)

	// DO NOT COMPILE A ROUTING GRAPH AGAINST A LAYOUT NOBODY HAS MEASURED.
	//
	// Until the probe lands, e.source is routing.DefaultSource(): six stereo
	// tracks that exist so the routing editor has something to draw, not a claim
	// about what is arriving. reconcileMeters and stemPlanFor both refuse on
	// exactly this — see the comment at reconcileMeters, which spells out that
	// the zero-track check cannot catch it because the placeholder HAS tracks.
	// Destinations were the one process-building consumer that read e.source raw,
	// and they are the ones that matter most.
	//
	// Two ways it goes wrong, and the second is the reason this is a guard rather
	// than a warning. A profile naming a track the stream does not have emits
	// `[0:a:5]` and FFmpeg refuses to start, so the destination crash-loops —
	// loud, and diagnosable. But the placeholder also claims Channels: 2 on every
	// track, so a real 5.1 track compiles to `pan=stereo|c0=c0|c1=c1`, which is
	// VALID FFmpeg: the destination starts, stays up, and publishes front L/R
	// only. Centre — where dialogue lives — is discarded, with no error anywhere.
	//
	// A silence tier substitutes synthTrack() above, which IS a measured layout,
	// so that case is known and proceeds normally.
	//
	// TWO THINGS THIS GUARD GOT WRONG ON THE WAY IN, both found by the failover
	// suite, and both worth stating because the wrong versions read as obviously
	// correct.
	//
	// It is DESTINATIONS ONLY. The first version returned from reconcileOutputs
	// outright, which also skipped the selector, the silence tier, the
	// renditions and playout. Nothing below compiles a routing graph against
	// e.source, so nothing below is exposed to the placeholder; holding them
	// took the slate off air during the outage the selector exists to cover, and
	// the late reconcile put a backwards DTS step in the output — the
	// discontinuity a receiving platform drops the connection on.
	//
	// And it asks MEASURED, not probed. probed means "a layout is arriving right
	// now", and probeLoop clears it after three idle rounds so the UI stops
	// claiming tracks nobody is sending — but it deliberately leaves e.source
	// alone. Only ingest start resets e.source to the placeholder. So an encoder
	// that stopped a moment ago still has a real, measured layout on file, and
	// holding on !probed refused to plan against it: a destination added during
	// a failover could not start until the primary came back. The literal read
	// of the probe is the same mistake holdSilence exists to prevent one tier
	// down — see the comment there.
	//
	// THE HOLD HAS AN EXIT, and needing one is not hypothetical. wantSilence
	// itself requires `measured`, so a probe that can NEVER succeed -- a missing
	// or broken ffprobe, an unidentifiable stream -- left silenceSig empty and
	// measured false forever. Every destination stayed down permanently, with
	// the one tier that could have lifted the hold structurally unable to.
	//
	// So after enough consecutive failures the layout is declared unmeasurable
	// and destinations are planned PROVISIONALLY: the guessed pan matrices are
	// replaced by a runtime downmix, so a wrong layout folds audibly instead of
	// discarding dialogue in silence. That is the property the hold existed to
	// protect, and once it holds by construction the hold is no longer earning
	// its cost. See routing.CompileProvisional.
	//
	// A timeout was the other candidate and is worse: it reintroduces the
	// original bug on a schedule, because it fires just as readily while a probe
	// is merely slow. This fires only when probing has actually failed, and it
	// reverts the instant one succeeds.
	//
	// AND A CEILING ON THE CLOCK, because the count above is blind to time: it
	// only advances while the relay is flowing, so a stream that goes quiet and
	// back can sit held indefinitely without five failures ever accruing. See
	// holdCeiling, which is set above this path's own worst case so it cannot
	// preempt it on a stream that is genuinely being probed.
	now := time.Now()
	unmeasurable := !measured && (e.probeUnmeasurable() || e.holdExpired(now))
	holdDests := !measured && silenceSig == "" && !unmeasurable
	// Stamped from the decision, so the clock starts with the hold and cannot
	// keep running once it is over.
	//
	// THE CLOCK RUNS ONLY WHILE A STREAM HAS BEEN SEEN, AND ONCE THE CEILING HAS
	// FIRED IT STAYS FIRED. Both halves were found on staging (OBS bridge, two
	// destinations started two seconds apart). The ceiling is about probing that
	// is not happening, but it was stamped by the first held reconcile -- at
	// boot on an idle box -- so it had expired long before an encoder connected.
	// The first start then went out provisionally, and the pass that let it out
	// cleared the clock; the very next reconcile (the second start) held again,
	// planned nothing and tore the first destination down, to start it again
	// when the probe finally landed. Waiting is the only behaviour that cannot
	// do that, so the clock does not run before there is a stream to probe, and
	// an expiry is kept until a layout is measured or the ingest is invalidated.
	e.advanceHoldClock(holdDests, unmeasurable, now)
	// Published from the decision itself, not recomputed anywhere else, so
	// /status cannot disagree with the reconcile about why nothing is running.
	// Cleared on every pass that does not hold, so a stale reason cannot outlive
	// the condition that produced it. The wording is holdStatusFor's.
	e.destHold.Store(holdStatusFor(holdDests))
	e.announceHold(holdDests, unmeasurable)

	// PLANNED AND STOPPED ALWAYS. ONLY THE START IS HELD.
	//
	// The obvious shape -- skip all three while held -- is wrong, and quietly
	// so. Everything below still tears down and replaces hubs: renditions,
	// the silence tier, the selector. Skipping stopDestinations leaves a
	// destination subscribed to a hub that is then closed under it, and closing
	// a hub only stops UDP delivery; it does not end the process. So FFmpeg sits
	// there "started", never restarting because nothing asked it to, receiving
	// nothing. It cost a file destination its entire 76-second run: zero bytes,
	// no error, and a suite that stayed green because the only check that would
	// have seen it was a note rather than an assertion.
	//
	// That ordering -- consumers stopped before their upstream is replaced -- is
	// the invariant the comment above reconcileSilence already states. The hold
	// has no business suspending it. Planning against the placeholder is
	// harmless in itself: the specs it produces are only ever read by
	// startDestinations, which is the one call that must not happen.
	// While held, plans is EMPTY rather than placeholder-derived, and that is a
	// second bug fixed in the same line. stopDestinations keeps a destination
	// whose running spec equals its planned one -- so a destination compiled
	// against a real stereo layout SURVIVED an unmeasured window, because the
	// placeholder is also stereo and produced an identical spec. The next stream
	// being 5.1 changed nothing: it kept running the old graph and published
	// front L/R, silently discarding centre. Exactly the failure the hold exists
	// to prevent, reached through the hold itself.
	//
	// Empty, not nil, and still passed: an unmeasured layout means no
	// destination's graph can be vouched for, so none may keep running. They
	// come back on the next reconcile once the probe lands.
	plans := map[int64]destPlan{}
	if holdDests {
		// A destination still running here was started against a layout that
		// has since been invalidated. It is stopped, and it was once stopped
		// without a word.
		e.logStoppedForHold()
	}
	if !holdDests {
		plans = e.planDestinations(destRows, wantRends, src, srcSig, unmeasurable)
	}
	e.stopDestinations(plans)
	for _, id := range stopRends {
		e.mu.Lock()
		r := e.rends[id]
		delete(e.rends, id)
		e.mu.Unlock()
		e.teardownRendition(r)
	}

	// One level above the renditions, in the window where nothing at all is
	// reading it. Both directions matter: appearing, it must be up before the
	// renditions that will read it; disappearing, its hub must not close under
	// one. Every consumer below reads e.downstreamHub(), which these decide.
	//
	// The selector goes second because its primary feed READS the silence
	// tier's hub: reconciled the other way round, a feed would be left holding
	// a subscription on a relay that had just closed.
	e.detachFeedForSilence(silenceSig)
	e.reconcileSilence(silenceSig)
	e.reconcileSelector(settings, selSig, silenceSig)

	byID := renditionsByID(rendRows)
	for _, id := range startRends {
		e.startRendition(byID[id], wantRends[id], fps, counts[id])
	}

	// After the renditions are up, so a variant never resolves an upstream that
	// has not started, and before the destinations, so the two consumer tiers
	// come up in a deterministic order.
	//
	// One asymmetry against stopDestinations, stated rather than hidden: a
	// variant whose rendition was removed in this same pass is torn down just
	// after that rendition's hub closed rather than just before. What it sees is
	// a UDP socket that stops delivering — the identical pause FFmpeg already
	// rides out on every rendition restart — and it lasts until the line below.
	if err := e.play.Reconcile(settings.Playout, e.playoutUpstream); err != nil {
		// Never fatal to the reconcile: playout is an output, and an output
		// that cannot be packaged must not stop the destinations from sending.
		e.log.Error("playout reconcile", "err", err)
	}

	if !holdDests {
		e.startDestinations(plans)
	}
	return nil
}

// logStoppedForHold names the destinations the hold is about to stop.
func (e *Engine) logStoppedForHold() {
	e.mu.RLock()
	var names []string
	for _, d := range e.dests {
		// proc == nil is included: stopDestinations tears those entries down
		// too, so leaving them out made the log understate what was stopped.
		if d != nil && d.row != nil {
			names = append(names, d.row.Name)
		}
	}
	e.mu.RUnlock()
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	e.log.Warn("stopping destinations: the ingest layout is not known, so the plan for them is empty; "+
		"they restart once it is measured or the hold gives up", "dests", names)
}

// renditionGone reports whether the store has no rendition with this id. A
// store error is "not gone": the message then stays the cautious "not
// running" rather than claiming a deletion nobody confirmed.
func (e *Engine) renditionGone(id int64) bool {
	if e.store == nil {
		return false
	}
	_, err := e.store.GetRendition(id)
	return errors.Is(err, db.ErrNotFound)
}

// playoutUpstream resolves which relay a playout variant reads: the ingest hub
// for a passthrough rung, the named rendition's own hub otherwise.
//
// It lives on the engine rather than in internal/playout because rendition.hub
// is unexported and in-package, which is the same reason upstreamHub does.
func (e *Engine) playoutUpstream(id *int64) (playout.Upstream, error) {
	if id == nil {
		e.mu.RLock()
		v := e.videoInfo
		e.mu.RUnlock()
		// Not e.hub: with a video-only ingest the source rung has to package the
		// silence tier's output, or it publishes a stream with no audio track
		// and every player that finds one refuses it.
		up := playout.Upstream{Hub: e.downstreamHub(), Label: "source:" + e.sourceLabel()}
		// From the probe, so the master playlist advertises the real ingest
		// rather than a guess. Absent before the first probe, which the
		// packager reads as "unknown" and omits.
		if v != nil {
			up.Width, up.Height = v.Width, v.Height
			// Copied, so the ingest's codec is the viewer's codec: an HEVC or
			// AV1 ingest is advertised as such and a browser that cannot
			// decode it can skip the rung.
			up.Codec = v.Codec
			up.Profile, up.Level, up.PixFmt = v.Profile, v.Level, v.PixFmt
		}
		return up, nil
	}
	e.mu.RLock()
	r := e.rends[*id]
	e.mu.RUnlock()
	if r == nil || r.hub == nil {
		// Packaging it anyway would publish a rung that resolves to a playlist
		// nothing ever writes a segment into.
		reason := "is not running"
		switch {
		case r != nil && r.err != "":
			reason = "failed to start: " + r.err
		case r == nil && e.renditionGone(*id):
			// A rung naming a rendition that was deleted. "Not running" sent
			// the operator looking for why it would not start; it never will.
			reason = "no longer exists; pick another rendition for this rung on the Playout page"
		}
		return playout.Upstream{}, fmt.Errorf("rendition %d %s", *id, reason)
	}
	return playout.Upstream{
		Hub: r.hub,
		// The id and the encode signature, never the name: the label rides in
		// the variant's restart hash, so labelling by name would cycle a live
		// muxer every time an operator renamed a tier. The id makes moving
		// between two identically configured tiers restart the variant onto the
		// hub it now has to read, which a signature alone would miss.
		Label:     "rendition:" + strconv.FormatInt(*id, 10) + ":" + r.spec,
		Width:     r.row.Width,
		Height:    r.row.Height,
		VideoKbps: r.row.VideoBitrate,
		Codec:     r.row.Encoder.Codec(),
	}, nil
}

func renditionLabel(row *db.Destination) string {
	if row.RenditionID == nil {
		return "passthrough"
	}
	return strconv.FormatInt(*row.RenditionID, 10)
}

// --------------------------------------------------------------- renditions

// wantedRenditions is the ref count made concrete: a shared encode earns a
// process from its first enabled destination and loses it with its last, so a
// tier nobody selects never appears here and never costs a core.
//
// counts comes from the database and omits renditions with no enabled
// destinations entirely; passthrough destinations are not counted because there
// is no process to ref-count.
func wantedRenditions(rows []*db.Rendition, counts map[int64]int, sig func(*db.Rendition) string) map[int64]string {
	want := map[int64]string{}
	for _, r := range rows {
		if counts[r.ID] > 0 {
			want[r.ID] = sig(r)
		}
	}
	return want
}

// diffRenditions splits the wanted encodes against the running ones. A changed
// signature appears in both lists, because a shared encode is replaced rather
// than adjusted: FFmpeg cannot change its output resolution mid-run, and the
// destinations copying its video have to be restarted onto the new stream
// anyway.
func diffRenditions(want, running map[int64]string) (start, stop []int64) {
	for id, sig := range running {
		if w, ok := want[id]; !ok || w != sig {
			stop = append(stop, id)
		}
	}
	for id, sig := range want {
		if r, ok := running[id]; !ok || r != sig {
			start = append(start, id)
		}
	}
	// Sorted so a reconcile is deterministic and reads the same in the log
	// twice running.
	slices.Sort(start)
	slices.Sort(stop)
	return start, stop
}

// renditionSig hashes everything the encode's command line depends on.
//
// Name and note are deliberately absent: renaming a tier must not interrupt the
// destinations riding it. The source frame rate is folded in only when the
// rendition inherits it, since that is the only case where the keyframe
// interval — counted in frames — depends on what the ingest is doing.
func renditionSig(r *db.Rendition, sourceFPS float64, silenceSig, dataDir string) string {
	parts := []string{
		strconv.Itoa(r.Width), strconv.Itoa(r.Height), strconv.Itoa(r.FPS),
		strconv.Itoa(r.VideoBitrate), string(r.Encoder), r.Preset,
		strconv.FormatFloat(r.GOPSeconds, 'g', -1, 64),
		// The rest of the rate-control triple. Both reach the command line --
		// rendition.go writes `-maxrate` and `-bufsize` from them -- so a
		// ceiling or buffer edit is a different encode. They were missing, which
		// meant the UI accepted the change, the row stored it, and the running
		// encoder kept the old ceiling until something else happened to restart
		// it. Exactly the Deinterlace defect above, in a different field.
		strconv.Itoa(r.MaxrateKbps), strconv.Itoa(r.BufsizeKbps),
		// Aspect conversion changes the filter chain without changing any
		// dimension, so it has to be named here or picking a mode would be
		// saved and never encoded.
		r.AspectMode, r.PadColor,
		// Deinterlace, for exactly the same reason -- and it was missing until
		// the overlay work went looking. Changing a rendition from progressive
		// to `all` was stored, shown in the UI, and never reached the running
		// encoder, because nothing in this list changed and the supervisor had
		// no reason to restart it.
		r.Deinterlace,
		// The overlay's SHAPE. Every field, because each one changes the filter
		// graph: a different anchor, width or opacity is a different encode.
		overlaySig(r.Overlay, dataDir),
		textSig(r.Text, dataDir),
		// Burned-in captions add a drawtext to the graph (#8).
		"captionBurn=" + string(r.CaptionBurn),
		// Which relay it reads. RenditionArgs copies audio with -map 0:a, so a
		// tier started against the raw ingest of a video-only stream produces a
		// video-only hub; it has to be restarted onto the silence tier when one
		// appears, and back off it when the ingest gains real tracks.
		silenceSig,
	}
	if r.FPS == 0 {
		parts = append(parts, strconv.FormatFloat(sourceFPS, 'g', -1, 64))
	}
	return hashStrings(parts)
}

// overlaySig hashes the overlay's shape, plus the image file's size and
// modification time.
//
// The file stat is here on purpose. Everything else in the signature is a
// database field, but an operator who replaces logo.png with a new one has
// changed the encode without changing a single row -- and without the stat the
// running encoder would keep compositing the old image until something
// unrelated restarted it. The file's CONTENTS are not read: a stat per
// reconcile is cheap, and hashing the bytes on every sweep is not.
func overlaySig(o db.RenditionOverlay, dataDir string) string {
	if !o.Active() {
		return ""
	}
	parts := []string{
		o.Image, o.Anchor,
		strconv.FormatFloat(o.WidthPct, 'g', -1, 64),
		strconv.FormatFloat(o.MarginXPct, 'g', -1, 64),
		strconv.FormatFloat(o.MarginYPct, 'g', -1, 64),
		strconv.FormatFloat(o.Opacity, 'g', -1, 64),
	}
	if fi, err := os.Stat(filepath.Join(dataDir, filepath.FromSlash(o.Image))); err == nil {
		parts = append(parts,
			strconv.FormatInt(fi.Size(), 10),
			strconv.FormatInt(fi.ModTime().UnixNano(), 10))
	} else {
		// A missing file is itself a state worth restarting on: once the
		// operator puts it there, the encode has to pick it up. Naming the
		// absence -- rather than silently omitting the stat -- means the
		// signature changes the moment the file appears.
		parts = append(parts, "missing")
	}
	return strings.Join(parts, "\x00")
}

// textSig is overlaySig for burned-in text.
//
// The FONT FILE is stat'ed as well as named, for exactly the reason the overlay
// image is: an operator who replaces MyStation.ttf in the fonts directory with
// a corrected version has changed what the stream looks like, and a signature
// built only from the stored name would not notice. Naming a missing font
// rather than omitting it means the encode restarts the moment the file
// appears.
func textSig(t db.RenditionText, dataDir string) string {
	if !t.Active() {
		return ""
	}
	parts := []string{
		t.Content, t.Font, t.Anchor, t.Color, t.BoxColor,
		strconv.FormatFloat(t.SizePct, 'g', -1, 64),
		strconv.FormatFloat(t.MarginXPct, 'g', -1, 64),
		strconv.FormatFloat(t.MarginYPct, 'g', -1, 64),
		strconv.FormatBool(t.Box),
		strconv.FormatFloat(t.BoxOpacity, 'g', -1, 64),
	}
	if p, err := textFontPath(t.Font, dataDir); err == nil {
		if fi, err := os.Stat(p); err == nil {
			parts = append(parts,
				strconv.FormatInt(fi.Size(), 10),
				strconv.FormatInt(fi.ModTime().UnixNano(), 10))
		} else {
			parts = append(parts, "missing")
		}
	} else {
		parts = append(parts, "unresolved")
	}
	return strings.Join(parts, "\x00")
}

// textFontPath resolves a stored font NAME to an absolute path.
//
// Empty means the built-in default, which is how a rendition that asks for text
// and names no font still draws: the shipping image has no system fonts, so
// leaving fontfile unset would fall through to fontconfig and find nothing.
func textFontPath(name, dataDir string) (string, error) {
	if strings.TrimSpace(name) == "" {
		name = ffmpeg.DefaultFont
	}
	return ffmpeg.FontPath(filepath.Join(dataDir, ffmpeg.FontsDirName), name)
}

// textSpecOf maps the stored text onto the filter's spec.
//
// A font that will not resolve yields NO TEXT rather than an error or a
// fallback. The alternatives are both worse: erroring takes the whole rendition
// off air over a caption, and silently substituting a different font ships a
// frame the operator did not design. Validation refuses a bad name at save
// time, so reaching here means the file was removed from under a running
// install -- and textSig has already made that a restart trigger, so the text
// returns by itself when the font does.
func textSpecOf(t db.RenditionText, dataDir string) *ffmpeg.TextSpec {
	if !t.Active() {
		return nil
	}
	font, err := textFontPath(t.Font, dataDir)
	if err != nil {
		// No logger here on purpose: this is called from renditionSpecOf, which
		// is a pure mapping the tests drive directly. The one production caller
		// notices the Active-but-nil case and logs it, so the silence is local
		// rather than total.
		return nil
	}
	return &ffmpeg.TextSpec{
		Text:       t.Content,
		FontFile:   font,
		Anchor:     ffmpeg.OverlayAnchor(t.Anchor),
		SizePct:    t.SizePct,
		Color:      t.Color,
		MarginXPct: t.MarginXPct,
		MarginYPct: t.MarginYPct,
		Box:        t.Box,
		BoxColor:   t.BoxColor,
		BoxOpacity: t.BoxOpacity,
	}
}

// captionBurnSpecOf is the burn-in of the programme's live captions for a tier
// set to draw them (#8): the programme's burn file (captions.BurnPath), which
// the captioner rewrites and drawtext re-reads every frame, in the built-in
// font on a translucent box. nil when the tier draws no captions, has no
// programme, or the font will not resolve, for the reason textSpecOf gives: a
// missing caption is a disappointment, a missing stream is an outage.
func captionBurnSpecOf(r *db.Rendition, dataDir string) *ffmpeg.TextSpec {
	if r.CaptionBurn == db.CaptionBurnOff || r.SourceID == nil || dataDir == "" {
		return nil
	}
	font, err := textFontPath(ffmpeg.DefaultFont, dataDir)
	if err != nil {
		return nil
	}
	anchor := ffmpeg.AnchorBottomCenter
	if r.CaptionBurn == db.CaptionBurnTop {
		anchor = ffmpeg.AnchorTopCenter
	}
	return &ffmpeg.TextSpec{
		TextFile:   captions.BurnPath(dataDir, *r.SourceID),
		FontFile:   font,
		Anchor:     anchor,
		SizePct:    0.05,
		Color:      "white",
		MarginYPct: 0.06,
		Box:        true,
		BoxColor:   "black",
		BoxOpacity: 0.6,
	}
}

// prepareBurnFile readies the burn file a tier is about to draw. drawtext stops
// on a missing file, so it is created. And when no captioner runs for the
// programme it is emptied: a crash inside a caption's hold window leaves the
// last caption in the file with its clear timer gone, and a restarted tier
// would otherwise draw it with nobody speaking.
func (e *Engine) prepareBurnFile(path string) error {
	e.mu.RLock()
	running := e.capt != nil
	e.mu.RUnlock()
	if running {
		return captions.EnsureBurnFile(path)
	}
	return captions.ClearBurnFile(path)
}

// overlaySpecOf resolves the stored relative path against the data directory.
//
// Joined to an absolute path only here, at process-build time, exactly as the
// slate image is. The stored value stays relative so it cannot be an absolute
// read primitive for whoever reaches the renditions API; db validation refuses
// traversal, and this is the one place the two halves meet.
func overlaySpecOf(o db.RenditionOverlay, dataDir string) *ffmpeg.OverlaySpec {
	if !o.Active() {
		return nil
	}
	opacity := o.Opacity
	if opacity <= 0 {
		// A row stored before opacity existed, or one saved as 0. Treated as
		// fully opaque rather than fully transparent: an invisible watermark is
		// indistinguishable from a broken one, and the operator asked for a
		// watermark.
		opacity = 1
	}
	return &ffmpeg.OverlaySpec{
		ImagePath:  filepath.Join(dataDir, filepath.FromSlash(o.Image)),
		Anchor:     ffmpeg.OverlayAnchor(o.Anchor),
		WidthPct:   o.WidthPct,
		MarginXPct: o.MarginXPct,
		MarginYPct: o.MarginYPct,
		Opacity:    opacity,
	}
}

// renditionSpecOf maps a stored rendition onto the encode's command line.
//
// There is no audio field to map, and there must never be one: RenditionArgs
// copies every audio track through with -c:a copy, which is what leaves the
// per-destination routing graphs downstream with the full multitrack ingest to
// work from.
func renditionSpecOf(r *db.Rendition, in, out string, sourceFPS float64, vaapiDevice, dataDir string) ffmpeg.RenditionSpec {
	return ffmpeg.RenditionSpec{
		Overlay:     overlaySpecOf(r.Overlay, dataDir),
		Text:        textSpecOf(r.Text, dataDir),
		Captions:    captionBurnSpecOf(r, dataDir),
		Deinterlace: ffmpeg.DeinterlaceMode(r.Deinterlace),
		// Only meaningful for the VAAPI encoders, and empty everywhere else.
		// Until this was threaded through, every VAAPI rendition fell back to
		// FFmpeg's built-in default node, so a machine with a second GPU could
		// not be told to use it -- the detection had always chosen a device,
		// and nothing ever asked for the answer.
		VAAPIDevice: vaapiDevice,
		InRelayURL:  in,
		OutRelayURL: out,
		Width:       r.Width,
		Height:      r.Height,
		FPS:         float64(r.FPS),
		SourceFPS:   sourceFPS,
		VideoKbps:   r.VideoBitrate,
		// Both 0 unless somebody set them, and RenditionArgs reads 0 as "derive
		// the CBR relationship" -- so an install that never touches these emits
		// the command line it always did. Until this mapping existed the fields
		// were on the spec, used by the argv builder, and reachable from
		// nowhere. #341.
		MaxrateKbps: r.MaxrateKbps,
		BufsizeKbps: r.BufsizeKbps,
		Encoder:     string(r.Encoder),
		Preset:      r.Preset,
		GOPSeconds:  r.GOPSeconds,
		Aspect:      ffmpeg.AspectMode(r.AspectMode),
		PadColor:    r.PadColor,
	}
}

// renditionEncoderProblem reports why this encoder cannot run here, or nil when
// nothing is known against it.
//
// Two different questions, asked in that order because they have two different
// answers. `ffmpeg -encoders` says what the BUILD registers; the test encode
// says what the MACHINE can do, and a stock Linux build lists nvenc, qsv, vaapi
// and amf on a box with no GPU in it at all. A saved rendition goes stale for
// the same reasons — the card was swapped, the driver was upgraded, the
// container lost its --device passthrough — and the failure has to name the
// cause here rather than leave FFmpeg crash-looping on a driver error nobody is
// reading.
//
// Both checks are silent when detection could not run: an empty encoder list
// and an unprobed encoder both mean "we do not know", and detection that could
// not answer must never be the thing that stops a stream.
func renditionEncoderProblem(tools *ffmpeg.Tools, encoder db.VideoEncoder) error {
	return renditionEncoderProblemIn(tools.Probed(context.Background(), false), encoder)
}

// renditionEncoderProblemIn is renditionEncoderProblem against one generation
// of detection, so a caller that also needs the GPU from it reads both at once.
func renditionEncoderProblemIn(snap ffmpeg.Probed, encoder db.VideoEncoder) error {
	if snap.Listed() && !snap.HasEncoder(string(encoder)) {
		return fmt.Errorf("this FFmpeg build has no %s encoder", encoder)
	}
	works, reason := snap.EncoderWorks(string(encoder))
	if works || ffmpeg.IsNotProbed(reason) {
		return nil
	}
	if reason == "" {
		reason = "the test encode failed without saying why"
	}
	return fmt.Errorf("%s did not pass its test encode on this machine: %s. "+
		"Choose a different encoder, or fix the driver and re-detect hardware from the rendition editor",
		encoder, reason)
}

// startRendition brings up one shared encode: a hub of its own, a subscription
// on the ingest hub for its input, and a supervised FFmpeg between them.
//
// consumers is the ref count that earned it a process, carried through for the
// log line only — the decision itself was made from the database.
func (e *Engine) startRendition(row *db.Rendition, spec string, sourceFPS float64, consumers int) {
	if row == nil {
		return
	}
	fail := func(err error) {
		// Recorded rather than returned: the destinations downstream have to be
		// told why they are not starting, and the next reconcile retries.
		e.mu.Lock()
		e.rends[row.ID] = &rendition{row: row, err: err.Error()}
		e.mu.Unlock()
		e.log.Error("start rendition", "rendition", row.Name, "err", err)
	}

	// ONE GENERATION of detection for the whole start: the verdict that lets
	// this encoder run and the render node it is told to use must come from the
	// same probe, or a re-detect in between starts it on a node nobody proved.
	snap := e.tools.Probed(context.Background(), isVAAPIEncoder(row.Encoder))
	if err := renditionEncoderProblemIn(snap, row.Encoder); err != nil {
		fail(err)
		return
	}

	port, err := e.allocPort()
	if err != nil {
		fail(err)
		return
	}
	// Its own hub, so its destinations read the encoded stream instead of the
	// ingest. Port 0 lets the kernel pick, well clear of the allocator's range.
	hub, err := relay.New(e.log, 0)
	if err != nil {
		e.releasePort(port)
		fail(err)
		return
	}

	// The selector's hub when the tier is running, the silence tier's when it
	// is not. RenditionArgs copies audio through untouched, so reading the raw
	// ingest of a video-only stream here would produce a rendition hub with no
	// audio track at all and break every destination on this tier.
	upstream := e.selectorHub()
	if upstream == nil {
		if err := e.selectorProblem(); err != nil {
			e.releasePort(port)
			_ = hub.Close()
			fail(err)
			return
		}
		if err := e.silenceProblem(); err != nil {
			e.releasePort(port)
			_ = hub.Close()
			fail(err)
			return
		}
		upstream = e.sourceHub()
	}

	subName := fmt.Sprintf("rendition:%d", row.ID)
	in, err := upstream.Subscribe(subName, port)
	if err != nil {
		e.releasePort(port)
		_ = hub.Close()
		fail(err)
		return
	}
	rspec := renditionSpecOf(row, in, hub.InputURL(), sourceFPS, e.vaapiDevice(row, snap), e.cfg.DataDir)
	// An FFmpeg with no drawtext filter must not be handed one.
	//
	// This is not a cosmetic guard. Found by running the renditions acceptance
	// suite against a Homebrew FFmpeg built without libfreetype: the graph is
	// rejected with "No such filter: 'drawtext'", the encode dies, the
	// supervisor restarts it, and it dies again. The whole rendition is off
	// air -- along with every destination feeding from it -- because somebody
	// asked for a caption.
	//
	// Dropping the text keeps the picture up. The same choice the unresolvable
	// font makes below, and for the same reason: a missing caption is a
	// disappointment, a missing stream is an outage.
	if rspec.Captions != nil && !e.tools.HasFilter("drawtext") {
		rspec.Captions = nil
		e.log.Warn("this FFmpeg has no drawtext filter, so live captions are not burned in; "+
			"the rendition runs without them rather than failing to start",
			"rendition", row.ID)
	}
	// drawtext refuses to start on a missing textfile, so the burn file is
	// created (empty, which draws nothing) before the encode is.
	if rspec.Captions != nil {
		if err := e.prepareBurnFile(rspec.Captions.TextFile); err != nil {
			e.log.Warn("live captions cannot be burned in: no burn file",
				"rendition", row.ID, "err", err)
			rspec.Captions = nil
		}
	}
	if rspec.Text != nil && !e.tools.HasFilter("drawtext") {
		rspec.Text = nil
		e.log.Warn("this FFmpeg has no drawtext filter, so no text is drawn; "+
			"the rendition runs without it rather than failing to start",
			"rendition", row.ID)
	}
	// Configured text that produced no spec means the font could not be
	// resolved. Validation refuses a bad name at save time, so this is a font
	// removed from under a running install. Said out loud, because the operator
	// otherwise sees a stream that starts fine and simply has no caption --
	// which is the failure mode this whole feature keeps trying to avoid.
	if row.Text.Active() && rspec.Text == nil && e.tools.HasFilter("drawtext") {
		e.log.Warn("rendition text has no usable font, so no text is drawn",
			"rendition", row.ID, "font", row.Text.Font)
	}
	args := ffmpeg.RenditionArgs(rspec)

	proc := e.newRelayConsumer(relayConsumer{
		name: subName, sub: subName, kind: procname.KindRendition, hub: upstream, args: args,
	})

	e.mu.Lock()
	// Shutdown may have run since this reconcile started; publishing under the
	// same lock Stop collects processes with is what keeps a late start from
	// becoming an orphaned encoder holding a UDP socket.
	if e.stopped {
		e.mu.Unlock()
		upstream.Unsubscribe(subName)
		e.releasePort(port)
		_ = hub.Close()
		return
	}
	e.rends[row.ID] = &rendition{
		row: row, proc: proc, hub: hub, in: upstream,
		port: port, subName: subName, spec: spec,
	}
	e.mu.Unlock()

	proc.Start()
	e.log.Info("rendition started", "rendition", row.Name, "encoder", row.Encoder,
		"bitrate", row.VideoBitrate, "consumers", consumers, "relayPort", hub.Port())
	e.noteReload("rendition", row.Name, AppliedRestart, "started")
}

func (e *Engine) teardownRendition(r *rendition) {
	if r == nil {
		return
	}
	e.noteReload("rendition", r.row.Name, AppliedRestart,
		"its encode signature changed, or nothing selects it any more")
	if r.proc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		_ = r.proc.Stop(ctx)
		cancel()
	}
	if r.subName != "" {
		// Its own input hub, which is not always the ingest's.
		in := r.in
		if in == nil {
			in = e.hub
		}
		in.Unsubscribe(r.subName)
	}
	if r.port != 0 {
		e.releasePort(r.port)
	}
	// After the process, so the encode is never writing into a closed socket.
	if r.hub != nil {
		_ = r.hub.Close()
	}
}

// auxSlot names one auxiliary child completely: its process slot, its port, its
// signature, its hub, and the subscriber name it registered under.
//
// #714. stopAux used to take (slot, name) as two arguments and recover the rest
// from a `switch name`. Two mistakes were available in that shape and both were
// silent:
//
//   - e.stopAux(&e.preview, "recorder") compiles and reads correctly. It stops
//     the preview, releases the RECORDER's port, unsubscribes "recorder" from
//     the ingest hub rather than the preview's, and leaks the preview's port
//     and subscription for ever.
//   - the switch had no default, so a fourth consumer left port == 0, skipped
//     the release, never cleared its signature, and left reconcile believing
//     the child was still running. Nothing failed and nothing logged.
//
// One argument means there is no second argument to mismatch, and a value per
// consumer means there is no switch to fall through. That is the whole device.
//
// This also brings the three aux consumers into line with every other
// subscriber in the package: destinations, renditions, feeds, silence,
// loudness, clips, captions and playout all store their name at subscribe time
// and reuse the STORED value at teardown. Recorder, preview and meters were the
// only three recomputing a bare string literal, and they were exactly the three
// routed through the switch.
type auxSlot struct {
	name string
	proc func(*Engine) **supervisor.Process
	port func(*Engine) *int
	sig  func(*Engine) *string
	// hub is the consumer's own hub pointer, or nil when it always reads the
	// ingest hub. The preview and meters read whichever tier is on air, so both
	// must unsubscribe from the hub they actually JOINED -- unsubscribing from
	// e.hub instead leaves a live subscription on a selector hub that is about
	// to close.
	hub func(*Engine) **relay.Hub
}

var (
	auxRecorder = auxSlot{
		name: recorderSubName,
		proc: func(e *Engine) **supervisor.Process { return &e.recorder },
		port: func(e *Engine) *int { return &e.recorderPort },
		sig:  func(e *Engine) *string { return &e.recorderSig },
	}
	auxPreview = auxSlot{
		name: previewSubName,
		proc: func(e *Engine) **supervisor.Process { return &e.preview },
		port: func(e *Engine) *int { return &e.previewPort },
		sig:  func(e *Engine) *string { return &e.previewSig },
		hub:  func(e *Engine) **relay.Hub { return &e.previewHub },
	}
	auxMeters = auxSlot{
		name: metersSubName,
		proc: func(e *Engine) **supervisor.Process { return &e.meters },
		port: func(e *Engine) *int { return &e.metersPort },
		sig:  func(e *Engine) *string { return &e.metersSig },
		hub:  func(e *Engine) **relay.Hub { return &e.metersHub },
	}
)

// allocPort and releasePort are the only two ways this engine touches the port
// pool, and between them they let the engine answer "what am I still holding?".
//
// #707/#708. The pool is 500 ports shared across EVERY engine, and Manager.Sync
// stops an engine on every source delete while the daemon keeps running. So a
// port an engine fails to give back is gone for the life of the process, and
// nothing reports it until Allocate starts failing -- at which point it fails
// everywhere at once and reads as an unrelated fault.
//
// StopWithin was giving four kinds back and not the others. Destinations,
// loudness, clips, captions, feeds, silence, backup and playlist went through a
// teardown that released; the recorder, preview, meters and renditions went
// through a bare `stop` helper that only called Stop. Measured: three ports plus
// one per rendition leaked on every engine shutdown, and the hub kept their
// subscriptions.
//
// A SET RATHER THAN A COUNT, because the point is the post-condition: after
// StopWithin has run, this engine should hold nothing, and heldPorts is what
// makes that checkable. A future child kind that takes a port without giving it
// back fails that check by name instead of silently shrinking the pool.
//
// This is not the full lease the issues propose -- Allocate returning a value
// whose Release is the only spelling, so a stale int cannot be released at all.
// That reaches Control and touches thirteen sites that store a bare int. This
// reaches Warning: the mistake is still available, and it announces itself at
// the moment it happens rather than a fortnight later.
// hubOr is the consumer's own hub when it joined one, and the ingest otherwise.
// The preview and meters read whichever tier is on air, so both must
// unsubscribe from the hub they actually JOINED.
func hubOr(own, fallback *relay.Hub) *relay.Hub {
	if own != nil {
		return own
	}
	return fallback
}

func (e *Engine) allocPort() (int, error) {
	p, err := e.alloc.Allocate()
	if err != nil {
		return 0, err
	}
	e.heldMu.Lock()
	if e.heldPorts == nil {
		e.heldPorts = map[int]struct{}{}
	}
	e.heldPorts[p] = struct{}{}
	e.heldMu.Unlock()
	return p, nil
}

// releasePort gives a port back, and refuses to give back one this engine does
// not hold.
//
// THE REFUSAL IS THE POINT, and it is #708. Release took a bare int and did
// `delete(a.held, p)`, so releasing a port twice silently un-held a port a
// DIFFERENT engine had since been given -- two engines pointed at one UDP port,
// which is precisely what the allocator's bind probe exists to prevent. The
// probe only masks it while the first owner's child is actually bound; during
// restart backoff, or between Allocate and Start, it is open.
//
// The reachable double-release: stopBackup deliberately does not clear
// d.backupPort (documented at destinations.go), so the struct still names a
// released port, and a later teardown releases it again.
func (e *Engine) releasePort(p int) {
	if p == 0 {
		return
	}
	e.heldMu.Lock()
	_, mine := e.heldPorts[p]
	delete(e.heldPorts, p)
	e.heldMu.Unlock()
	if !mine {
		// Not fatal: the port may legitimately belong to nobody now. What must
		// not happen silently is handing it back to the pool a second time,
		// because the pool may already have given it to someone else.
		e.log.Error("refusing to release a relay port this engine does not hold; "+
			"releasing it again would hand a port another engine may already own "+
			"back to the pool", "port", p)
		return
	}
	e.alloc.Release(p)
}

// heldPortCount is what StopWithin asserts on.
func (e *Engine) heldPortCount() int {
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	return len(e.heldPorts)
}

func (e *Engine) stopAux(a auxSlot) {
	e.mu.Lock()
	slot := a.proc(e)
	proc := *slot
	*slot = nil
	recorder := proc != nil && slot == &e.recorder
	if recorder {
		e.recorderStopping++
	}
	var port int
	// The ingest hub unless this consumer says otherwise. The meters sidecar and
	// the preview both read whichever tier is on air, so both unsubscribe from
	// the hub they actually JOINED -- unsubscribing from e.hub instead leaves a
	// live subscription on a selector hub that is about to close.
	hub := e.hub
	{
		pp := a.port(e)
		port, *pp = *pp, 0
		*a.sig(e) = ""
		if a.hub != nil {
			if hp := a.hub(e); *hp != nil {
				hub, *hp = *hp, nil
			}
		}
	}
	e.mu.Unlock()

	if proc != nil {
		func() {
			if recorder {
				defer e.recorderStopped()
			}
			ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
			defer cancel()
			_ = proc.Stop(ctx)
		}()
	}
	hub.Unsubscribe(a.name)
	if port != 0 {
		e.releasePort(port)
	}
}

// ------------------------------------------------------------------ probing

// observeHoldExpiry reconciles on the edge where the hold's clock expires, and
// returns the expired state for the next pass. Expiry is an edge, as the
// give-up is.
func (e *Engine) observeHoldExpiry(wasExpired bool) bool {
	expiredNow := e.holdExpired(time.Now())
	if expiredNow && !wasExpired {
		e.reconcileAfterHoldExpiry()
	}
	return expiredNow
}

// announceLayoutCleared tells the log and the event stream that the track layout
// was forgotten, when there was one to forget.
func (e *Engine) announceLayoutCleared(wasProbed bool) {
	if wasProbed {
		e.log.Info("ingest stopped; track layout cleared")
		e.bus.Publish(events.TypeSource, e.SourceInfo())
	}
}

// probeLoop keeps the ingest's track layout up to date.
//
// Probing costs a short-lived ffprobe against its own relay subscription. It
// runs often while the layout is unknown and slowly once it is settled, so a
// streamer who changes their OBS track count mid-session is picked up without
// a restart.
func (e *Engine) probeLoop(ctx context.Context) {
	fast := probeFastCadence
	slow := probeSlowCadence
	timer := time.NewTimer(fast)
	defer timer.Stop()

	// Probing is gated on the relay actually carrying data, not on the ingest
	// process being up. An SRT listener sits in "running" for as long as it
	// waits for a publisher, and conversely data can still be in flight while
	// the ingest is momentarily restarting. Bytes on the relay is the only
	// signal that means "there is a stream to probe".
	lastRx := e.hub.RxBytes()
	idleRounds := 0
	feeds := newFeedWatch(e)
	wasExpired := false

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		// Snapshotted BEFORE the bytes are read, so a stream-seen flag set from
		// this tick can be refused if the ingest changed under it.
		e.mu.RLock()
		gen := e.sourceGen
		e.mu.RUnlock()
		e.noteStreamSeen(gen, feeds.advanced(gen))
		// The ceiling is driven by this loop, not by whichever reconcile happens
		// to arrive: a stream that alternates between quiet and flowing never
		// produced a `changed` or a give-up flip, so nothing re-planned when the
		// clock ran out (#473). Expiry is an edge like the give-up is.
		wasExpired = e.observeHoldExpiry(wasExpired)

		rx := e.hub.RxBytes()
		flowing := rx > lastRx
		lastRx = rx

		next := fast
		if flowing {
			idleRounds = 0
			// The hold's exit is a STATE TRANSITION, not a layout change, and
			// reconciling only on `changed` left the exit inert.
			//
			// probeOnce returns false on every failure, so the fifth one -- the
			// one that declares the layout unmeasurable -- looked identical to
			// the four before it. The log line went out, and nothing re-planned:
			// destinations stayed held until some unrelated HTTP request
			// happened to call Reconcile, which on an unattended box is never.
			// The fix for a permanent outage that was itself permanently inert.
			wasUnmeasurable := e.probeUnmeasurable()
			changed := e.probeOnce(ctx)
			if changed || e.probeUnmeasurable() != wasUnmeasurable {
				// Layout changed: the meters process and every destination
				// graph were built against the old one, and a rendition that
				// inherits the source frame rate has a keyframe interval
				// derived from it. The recorder is in this list only when it
				// is writing stems, which are planned one per probed track —
				// its signature is unchanged otherwise, so this costs nothing.
				//
				// UNDER reconcileMu, which this used to skip. Reconcile holds it
				// end to end (see the field comment); this path is the only other
				// production caller of reconcileOutputs, and unserialised the two
				// now DISAGREE where they used to agree. `measured` flips inside
				// the probeOnce just above, so a Reconcile that snapshotted
				// measured=false is still mid-pass holding an empty plan set
				// while this pass sees measured=true and starts every
				// destination -- then that pass reaches stopDestinations({}) and
				// tears down everything this one just started. Nothing restarts
				// them: the layout is stable so no later probe reports `changed`,
				// and Reconcile is event-driven with no ticker.
				//
				// Taken HERE, not inside reconcileOutputs: Reconcile already
				// holds it when it calls that, and the mutex is not reentrant.
				// The whole downstream sequence, not a subset of it: see
				// reconcileDownstream for what a hand-copied subset cost (#612).
				settings := e.Settings()
				e.reconcileMu.Lock()
				err := e.reconcileDownstream(settings)
				e.reconcileMu.Unlock()
				if err != nil {
					e.log.Warn("ingest layout changed but the outputs could not be reconciled; "+
						"the next reconcile will", "err", err)
				}
				e.publishStatus()
			}
			e.mu.RLock()
			probed := e.probed
			e.mu.RUnlock()
			if probed {
				next = slow
			}
		} else {
			idleRounds++
			// The stream has stopped. Forget the layout so the UI stops
			// claiming tracks that are no longer arriving, and so the next
			// stream is probed promptly rather than on the slow cadence.
			if idleRounds >= 3 {
				e.mu.Lock()
				wasProbed := e.probed
				e.clearProbed()
				e.mu.Unlock()
				e.announceLayoutCleared(wasProbed)
			}
		}
		timer.Reset(next)
	}
}

// probeFailedNow counts a probe that measured nothing and says so at the level
// the situation deserves, which depends on whether a layout is ALREADY MEASURED.
//
// The messages used to be unconditional, and after a layout had been measured
// both of them were false. "destinations are held until a layout is measured"
// describes a hold that is not happening; "starting destinations with a runtime
// downmix instead of their routing matrices" describes a switch that is not
// happening either. Both branches in reconcileOutputs are guarded by !measured
// -- verified, so nothing was ever actually held or downmixed on this path --
// but a log line that asserts a state transition the engine did not make is a
// bug in its own right.
//
// It became routine rather than rare with the probe's read timeout: a probe now
// FAILS on a relay that has gone quiet instead of blocking until something kills
// it, and a source selector produces quiet relays several times a minute around
// a slate. Alarming lines printed on an ordinary slate transition are how an
// operator learns to ignore the line that matters -- and worse, how a genuine
// downmix gets dismissed as "it always says that".
//
// So after a measurement stands, the honest report is a probe that failed with
// no consequence, at INFO, and the real risk if it keeps failing is STALENESS --
// the engine is trusting a cached layout, not falling back to a guessed one.
func (e *Engine) probeFailedNow(err error) {
	e.mu.RLock()
	measured := e.measured
	e.mu.RUnlock()

	n := e.probeFails.Add(1)
	first := !e.probeFailed.Swap(true)

	if measured {
		if first {
			e.log.Info("ingest probe failed; keeping the layout already measured",
				"err", err, "source", e.sourceID)
		} else if n == probeGiveUp {
			e.log.Warn("ingest probes keep failing; the layout in use is the last one measured and may no longer match the stream",
				"failures", n, "err", err, "source", e.sourceID)
		}
		return
	}

	if first {
		e.log.Warn("ingest probe failed; destinations are held until a layout is measured",
			"err", err, "source", e.sourceID)
	} else if n == probeGiveUp {
		// The transition out of the hold, said once and plainly. An operator
		// whose destinations just came up carrying an approximate mix needs
		// to be able to find out why from the log alone.
		e.log.Warn("ingest layout cannot be measured; starting destinations with a runtime downmix instead of their routing matrices",
			"failures", n, "err", err, "source", e.sourceID)
	}
}

func (e *Engine) probeOnce(ctx context.Context) bool {
	port, err := e.allocPort()
	if err != nil {
		// THE THIRD WAY TO MEASURE NOTHING, and it used to be the only one that
		// said nothing and counted for nothing. Allocate walks the whole range
		// binding each candidate, so it fails under exactly the conditions that
		// make everything else here fragile: a box with many children and not
		// enough free UDP ports.
		//
		// Returning silently made that a PERMANENT, INVISIBLE hold. Destinations
		// are held until a layout is measured; the hold's exit needs
		// probeGiveUp consecutive failures; and a probe that never ran recorded
		// no failure. So the one condition where the box is too loaded to probe
		// was the one condition the exit could not reach.
		//
		// Counted and logged like an ffprobe failure, because to the hold they
		// are the same event: no layout was measured, and the reason it was not
		// is not something waiting longer will change.
		e.probeFailedNow(fmt.Errorf("no free relay port to probe the ingest: %w", err))
		return false
	}
	defer e.releasePort(port)

	name := "probe"
	url, err := e.hub.Subscribe(name, port)
	if err != nil {
		// #711. Counted like an ffprobe failure, for the reason the port
		// refusal above states: no layout was measured, and the reason is not
		// something waiting longer will change. The deferred Unsubscribe is
		// NOT armed, because this probe holds no subscription to remove and
		// removing the name would cut off whoever does.
		e.probeFailedNow(fmt.Errorf("the probe's relay name is already in use: %w", err))
		return false
	}
	defer e.hub.Unsubscribe(name)

	// Captured BEFORE the read, checked before the write. Everything between is
	// up to ten seconds during which the ingest can be restarted or switched to
	// another transport; see sourceGen.
	e.mu.RLock()
	gen := e.sourceGen
	e.mu.RUnlock()

	pctx, cancel := context.WithTimeout(ctx, probeAttemptTimeout)
	defer cancel()

	res, err := ffmpeg.Probe(pctx, e.tools.FFprobe, url, 3)
	if err != nil {
		// SAY SO. This used to return silently, and silence here is expensive:
		// destinations are held until a probe lands, so a probe that can never
		// land (missing ffprobe, an unusable stream) leaves every destination
		// down with nothing anywhere explaining why.
		//
		// Logged once per run of failures rather than every time. probeLoop
		// retries on a 3s cadence while bytes are flowing, and an unconditional
		// line here would bury the rest of the log within minutes.
		e.probeFailedNow(err)
		return false
	}
	if e.probeFailed.Swap(false) {
		e.log.Info("ingest probe recovered", "source", e.sourceID)
	}
	// A probe that succeeded and found no audio is a RESULT, not a failure, and
	// it used to be thrown away here. It is the only evidence that an ingest is
	// video-only, which is what the silence tier is started from — and without
	// it a destination on such a stream was compiled against six assumed tracks
	// and then crash-looped mapping audio that was never there.
	//
	// It still has to be a probe that ran: `err != nil` above returns early, so
	// "we could not ask" never reaches this and never synthesises anything.
	if res.Video == nil && len(res.Audio) == 0 {
		// Neither video nor audio is not a video-only stream, it is a probe that
		// read a few packets of something it could not identify yet.
		//
		// COUNTS TOWARD GIVING UP. A probe that ran and identified nothing is
		// exactly as unmeasurable as one that could not run, and this is the
		// "unidentifiable stream" case the hold's exit was written for. The
		// reset used to sit above this return, so this branch cleared the
		// counter on every attempt and it could never reach probeGiveUp --
		// which left the one shape the exit most needed to cover wedged in the
		// hold forever. Both reviewers found it independently.
		e.probeFails.Add(1)
		return false
	}
	// Reset only once there is a real result to commit. Anything that returns
	// before this point failed to measure the layout, whatever the reason.
	//
	// AND THAT INCLUDED A RETURN BELOW THIS LINE, which is why the reset moved.
	// The stale-generation discard commits nothing -- the stream it measured is
	// no longer arriving -- but it used to run AFTER the counter had already been
	// cleared, so a probe that measured nothing reported the same thing to the
	// hold's exit as one that measured everything. Same shape as the
	// identified-nothing branch above, whose comment records it being found by
	// two reviewers; the fix was applied to that branch and not to this one.
	//
	// It matters because the two conditions compound. A probe takes up to ten
	// seconds, and the window where an ingest restarts is exactly the window
	// where the encoder is least stable -- so on a loaded box every probe can be
	// discarded as stale, each one resetting the counter that is supposed to end
	// the wait, and destinations stay held with nothing in the log to say why.
	src := routing.Source{}
	for _, a := range res.Audio {
		src.Tracks = append(src.Tracks, routing.Track{
			Index: a.Index, Channels: a.Channels, Codec: a.Codec,
			Layout: a.Layout, Language: a.Language, Title: a.Title,
		})
	}

	e.mu.Lock()
	// The frame rate counts as a change because a rendition that inherits it
	// converts its keyframe interval from seconds into frames; a rendition
	// started before the first probe is running on the assumed rate.
	changed := !sameSource(e.source, src) || !e.probed ||
		probedFPS(e.videoInfo) != probedFPS(res.Video)
	if e.sourceGen != gen {
		// The ingest was restarted or switched while this probe was reading, so
		// what it measured belongs to a stream that is no longer arriving.
		// Committing it would mark a dead transport's layout `measured` under
		// the new mode and satisfy the guard permanently.
		//
		// The counter is deliberately LEFT ALONE rather than cleared or
		// incremented. Clearing it is the bug above. Incrementing it would be
		// wrong too: a restart is not evidence that the layout cannot be read,
		// and reconcileIngest already resets the count for each new stream on
		// purpose -- the failures are about THIS stream.
		e.mu.Unlock()
		return false
	}
	// Committing, so the layout was measured: this is the real result the reset
	// was always meant to be paired with.
	e.probeFails.Store(0)
	e.commitProbe(src, res.Video, res.Audio, e.settings.Ingest.Mode)
	e.mu.Unlock()

	if changed {
		e.log.Info("ingest layout probed", "audioTracks", len(src.Tracks))
		e.bus.Publish(events.TypeSource, e.SourceInfo())
		// #674: any destination started before this moment characterised an
		// input that did not yet carry audio, and FFmpeg never re-probes. This
		// is the earliest instant a fresh probe would succeed.
		if len(src.Tracks) > 0 {
			e.reprobeDestinationsThatNeverPublished("ingest layout probed")
		}
		// #627: the video codec is the ENCODER's choice and is only knowable
		// here, so this is the first moment an operator can be told that an
		// HEVC or AV1 ingest will be rejected by a named destination -- rather
		// than learning it from the platform.
		if res.Video != nil {
			if rows, derr := e.store.ListDestinationsBySource(e.sourceID); derr == nil {
				e.warnVideoCodec(res.Video.Codec, rows)
			}
		}
	}
	return changed
}

// probedFPS is the ingest's frame rate, or 0 while it is unknown — which the
// rendition builder reads as "assume a conservative rate".
func probedFPS(v *ffmpeg.VideoStream) float64 {
	if v == nil {
		return 0
	}
	return v.FrameRate
}

func sameSource(a, b routing.Source) bool {
	if len(a.Tracks) != len(b.Tracks) {
		return false
	}
	for i := range a.Tracks {
		if a.Tracks[i].Index != b.Tracks[i].Index ||
			a.Tracks[i].Channels != b.Tracks[i].Channels ||
			a.Tracks[i].Codec != b.Tracks[i].Codec {
			return false
		}
	}
	return true
}

// annotate attaches the operator's stored track roles to a probed layout.
//
// It is deliberately the ONLY place annotations meet a Source. The probe
// overwrites e.source wholesale from ffprobe on every reconnect, so anything
// stored on that struct would vanish the first time the encoder blinked; going
// through here means the roles survive a reconnect without sameSource() having
// to know they exist.
func (e *Engine) annotate(src routing.Source) routing.Source {
	anns := e.Settings().Ingest.Annotations
	if len(anns) == 0 {
		return src
	}
	return src.WithAnnotations(anns)
}

// Source returns the track layout a routing profile is compiled against.
//
// That is the ingest's own layout, except while the silence tier is standing in
// for a video-only ingest — then it is the tier's single synthetic track,
// because that is what every destination below it actually receives. Callers
// that compile a graph must see the same layout the engine compiles against, or
// the routing editor and the running destination disagree.
func (e *Engine) Source() routing.Source {
	e.requireEngine("Source")
	return e.effectiveSource()
}

// SourceKnown is Source plus whether that layout is a MEASUREMENT or the
// placeholder, so a caller can say which it is showing.
//
// Source() alone discards the bit, and every API path that compiles a routing
// preview used it. The result was that an unprobed engine handed the operator a
// filterComplex containing [0:a:5] and 2-channel pans, labelled as their
// destination's routing, while reconcileOutputs was refusing to run that very
// graph -- the screen and the process disagreeing, in the direction that makes
// the placeholder look authoritative.
//
// Deliberately NOT a refusal. Configuring destinations before any stream has
// connected is the normal order (see the refuseIfSilent reasoning in the API),
// so the preview stays; it just has to admit what it is compiled from.
//
// With no engine at all the answer is the placeholder and false — the same
// shape an engine that has not probed yet gives, so the routing editor has a
// layout to draw and is still told not to believe it. The guard is on the
// exported method and NOT on effectiveSourceKnown, deliberately: Source()
// discards the "known" bit, and every caller of that compiles a command line
// from what it gets back. Those refuse at the API boundary instead of being
// handed six tracks that do not exist. See Engine.Status.
func (e *Engine) SourceKnown() (routing.Source, bool) {
	if e == nil {
		return routing.DefaultSource(), false
	}
	return e.effectiveSourceKnown()
}

// SourceInfo is the ingest layout as the API reports it.
type SourceInfo struct {
	// ID and Name identify the programme this snapshot belongs to. They are
	// here because a Status handed to anything outside the WebSocket -- MQTT
	// telemetry, Home Assistant discovery -- has to say which source it
	// describes, and until now nothing in the payload did.
	ID     int64               `json:"id"`
	Name   string              `json:"name"`
	Probed bool                `json:"probed"`
	Tracks []routing.Track     `json:"tracks"`
	Video  *ffmpeg.VideoStream `json:"video,omitempty"`
	// Synthetic reports that Tracks describes the silence tier's output rather
	// than the ingest's. The routing editor has to be shown the layout the
	// graphs are actually compiled against, or an operator on a video-only
	// ingest would be offered nothing to route.
	Synthetic bool `json:"synthetic,omitempty"`
	// Annotations is what the operator has said each track is. omitempty so an
	// install that has never opened the roles editor sends the payload it
	// always did.
	Annotations []routing.TrackAnnotation `json:"annotations,omitempty"`
	// MetersDropped is how many TRAILING tracks the metering process could not
	// cover, because amerge refuses past 64 channels.
	//
	// ffmpeg.MetersDropped has computed this since the limit was introduced,
	// and its comment says why: so a wide ingest "degrades visibly instead of
	// silently metering a prefix and letting an operator believe a track is
	// silent when it is merely unmeasured". Nothing carried it out of that
	// package, so the degradation was not visible anywhere and the meters page
	// drew flat bars indistinguishable from real silence -- on the one page
	// whose entire job is telling those two apart.
	//
	// Zero for every ingest anyone is likely to send: 32 stereo tracks fit. It
	// is omitempty for exactly that reason, so the common payload is unchanged.
	MetersDropped int `json:"metersDropped,omitempty"`
}

// SourceInfo returns the layout downstream graphs are compiled against, which
// is the probe's unless the silence tier is standing in for it.
//
// With no engine the zero value says exactly what is true: id 0, unprobed, no
// tracks. Unlike Status this needs no empty-slice fixing up — types.ts already
// declares tracks nullable, because an unprobed engine has always answered that
// way. See Engine.Status.
func (e *Engine) SourceInfo() SourceInfo {
	if e == nil {
		return SourceInfo{}
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.sourceInfoLocked()
}

// sourceInfoLocked is SourceInfo for a caller that already holds e.mu.
//
// It exists so Status can read the process states and the source layout under
// ONE acquisition instead of two. Between two acquisitions a reconcile can land,
// and the snapshot then pairs the ingest's state with a layout from a different
// instant -- "running" beside a track list that has just been invalidated, which
// reads to an operator as a fault that is not there.
//
// It does not make the WHOLE snapshot atomic, and that is deliberate rather than
// forgotten: Renditions, Loudness, ClipBuffer and Failover go to the database or
// to subsystems with their own mutexes, and holding e.mu across a database query
// to tidy a display inconsistency would be a bad trade. See status.go.
func (e *Engine) sourceInfoLocked() SourceInfo {
	src, video := e.source, e.videoInfo
	synthetic := e.silence != nil && e.silence.hub != nil
	if synthetic {
		src = synthTrack()
	}
	// Computed from the SAME track list this snapshot reports, not from what
	// the running meters process happens to have been started with. Those can
	// differ for one reconcile, and the number an operator reads must describe
	// the layout beside it rather than a previous one.
	chans := make([]int, 0, len(src.Tracks))
	for _, t := range src.Tracks {
		chans = append(chans, t.Channels)
	}
	return SourceInfo{
		ID: e.sourceID, Name: e.sourceName,
		Probed: e.probed, Tracks: src.Tracks, Video: video, Synthetic: synthetic,
		Annotations:   e.settings.Ingest.Annotations,
		MetersDropped: ffmpeg.MetersDropped(chans),
	}
}

// ------------------------------------------------------- loudness compliance

// The loudness tier: one EBU R128 analyser per running destination, reading
// the same relay that destination reads and applying the same compiled routing
// graph, so what it measures is what the platform receives.
//
// It is the LAST thing reconciled and the first thing that may fail. Nothing
// downstream reads its hub, no destination waits on it, and an analyser that
// cannot start leaves a report saying so rather than taking anything off air.
// That is the whole reason it is a separate process — see meters.Args for the
// CPU tradeoff that buys.
const (
	// loudnessPublishInterval throttles the WebSocket. ebur128 prints at 10 Hz
	// and integrated loudness moves at the speed of a programme, so a push per
	// second is already faster than the number can change meaningfully.
	loudnessPublishInterval = time.Second
	loudnessSubPrefix       = "loudness:"
)

// loudKey names one analyser: a destination and the mix it measures. A
// destination with a VOD track has two, and they are reconciled separately.
type loudKey struct {
	id  int64
	mix string
}

// liveKey is the analyser for a destination's live mix, the one every
// destination has.
func liveKey(id int64) loudKey { return loudKey{id: id, mix: meters.MixLive} }

// vodKey is the analyser for a destination's VOD mix. It exists only where the
// destination's running graph carries a second mix.
func vodKey(id int64) loudKey { return loudKey{id: id, mix: meters.MixVOD} }

// loudKeysSorted orders analysers by destination, live before VOD, so anything
// that walks them (the monitoring page, a reconcile) does not reshuffle.
func loudKeysSorted[V any](m map[loudKey]V) []loudKey {
	keys := make([]loudKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b loudKey) int {
		if a.id != b.id {
			if a.id < b.id {
				return -1
			}
			return 1
		}
		return strings.Compare(a.mix, b.mix) // "live" sorts before "vod"
	})
	return keys
}

// loudnessMon is one analyser's running process.
type loudnessMon struct {
	proc    *supervisor.Process
	hub     *relay.Hub
	port    int
	subName string
	// sig hashes everything the analyser's command line and its verdict depend
	// on, so editing an unrelated destination never cycles a healthy meter.
	sig string
}

// loudnessPlan is what one analyser should look like.
type loudnessPlan struct {
	key      loudKey
	id       int64
	name     string
	hub      *relay.Hub
	compiled routing.Result
	// sink is the mix label this analyser must terminate and not measure: the
	// other half of a paired graph. See meters.Spec.Sink.
	sink   []string
	target meters.Target
	sig    string
}

// loudnessWanted is the analyser set this reconcile should end with.
//
// Only destinations that are actually RUNNING earn one. A destination that is
// disabled, broken or waiting on a rendition is sending nothing, and metering
// nothing would produce a confident -70 LUFS that reads like a mixing fault.
// A destination earns a VOD analyser only where its running graph carries a
// second mix, which is what it actually publishes.
func (e *Engine) loudnessWanted(s db.Settings) map[loudKey]loudnessPlan {
	e.mu.RLock()
	defer e.mu.RUnlock()

	// Gated on the existing meters switch, which is the one an operator
	// already reaches for when they want the measurement processes to stop.
	if !e.loudnessTierWantedLocked(s) {
		return nil
	}
	out := make(map[loudKey]loudnessPlan, 2*len(e.dests))
	for id, d := range e.dests {
		if p, ok := loudnessPlanFor(liveKey(id), d); ok {
			out[p.key] = p
		}
		if p, ok := loudnessPlanFor(vodKey(id), d); ok {
			out[p.key] = p
		}
	}
	return out
}

// loudnessTierWantedLocked is the gate above, factored out so that the answer
// the Meters page's switch reads back and the answer reconcile acts on cannot
// drift apart. The page used to seed that switch from a hardcoded `true`, which
// is why this needs an accessor at all.
//
// Caller holds e.mu (read or write).
func (e *Engine) loudnessTierWantedLocked(s db.Settings) bool {
	return !e.stopped && !e.loudOff && s.Meters.Enabled
}

// LoudnessMonitorEnabled reports whether the analyser tier is currently wanted:
// the operator's SetLoudnessMonitor override AND the meters switch it follows.
//
// A CONTROL rather than a warning: the Meters page cannot assert a state it has
// not been told, so it asks. Nil receiver for the same reason Loudness has one
// -- an install with no source has no engine and still renders the page.
func (e *Engine) LoudnessMonitorEnabled() bool {
	if e == nil {
		return false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.loudnessTierWantedLocked(e.settings)
}

// loudnessPlanFor derives one analyser's plan, or reports that it earns none.
//
// SEPARATED OUT SO THE PREDICATE CAN BE ASKED TWICE. It is evaluated once when a
// reconcile decides what it wants, and again in startLoudness under the lock that
// publishes the monitor -- because those are two different moments and the
// destination can be deleted in between. Inlining it in loudnessWanted, which is
// where it used to live, made the second check impossible to write without
// duplicating the first and letting the two drift.
//
// Pure in d, and takes no lock: both callers already hold one.
//
// THE SIGNATURE HASHES THE UNMASKED GRAPH. d.spec masks live levels so that a
// fader does not restart the publisher. The analyser has no such obligation: a
// fader that moved while its analyser kept the old level would show a muted
// track as loud, so the level is part of what it is judged on, and a change
// cycles the analyser (cheap; it is not the publisher).
func loudnessPlanFor(k loudKey, d *destination) (loudnessPlan, bool) {
	if d == nil || d.proc == nil || d.hub == nil || d.err != "" || d.compiled.FilterComplex == "" {
		return loudnessPlan{}, false
	}
	routingPlatform := routing.PlatformFor(string(d.row.Platform), string(d.row.Kind))
	var loud *routing.Loudness
	out, sink := d.compiled.OutLabel, []string{}
	switch k.mix {
	case meters.MixLive:
		loud = d.row.Profile.Loudness
		if d.compiled.SecondOutLabel != "" {
			sink = []string{d.compiled.SecondOutLabel}
		}
	case meters.MixVOD:
		if d.compiled.SecondOutLabel == "" {
			return loudnessPlan{}, false
		}
		// The VOD mix is judged against its own target when it has one, and
		// against the platform's otherwise. The live mix's target is not
		// inherited, because the VOD mix is a different programme.
		if d.row.VODProfile != nil {
			loud = d.row.VODProfile.Loudness
		}
		out, sink = d.compiled.SecondOutLabel, []string{d.compiled.OutLabel}
	default:
		return loudnessPlan{}, false
	}
	t := meters.TargetFor(loud, routingPlatform)
	return loudnessPlan{
		key: k, id: k.id, name: d.row.Name, hub: d.hub, compiled: d.compiled,
		sink: sink, target: t,
		// The graph is hashed as compiled, levels included, and out is part of
		// it: the same graph measured at the other label is another analyser.
		sig: hashStrings([]string{d.spec, d.compiled.FilterComplex, k.mix, out, strings.Join(sink, ","), t.Sig()}),
	}, true
}

// reconcileLoudness starts, stops and cycles the analysers to match.
func (e *Engine) reconcileLoudness(s db.Settings) {
	// An Engine assembled field by field rather than through New has neither,
	// and there is nothing here worth panicking a reconcile over.
	if e.loudStore == nil || e.loud == nil {
		return
	}
	want := e.loudnessWanted(s)

	e.mu.Lock()
	var stop []*loudnessMon
	for k, m := range e.loud {
		if p, ok := want[k]; ok && p.sig == m.sig {
			continue
		}
		stop = append(stop, m)
		delete(e.loud, k)
	}
	e.mu.Unlock()

	for _, m := range stop {
		e.teardownLoudness(m)
	}

	keys := loudKeysSorted(want)
	keep := make(map[meters.Key]bool, len(want))
	for _, k := range keys {
		keep[meters.Key{ID: k.id, Mix: k.mix}] = true
	}
	for _, k := range keys {
		e.mu.RLock()
		running := e.loud[k] != nil
		e.mu.RUnlock()
		if running {
			continue
		}
		e.startLoudness(want[k])
	}
	// Reports outlive their analyser by exactly one reconcile, which is what
	// stops a deleted destination, or a VOD mix that was switched off, being
	// pushed to browsers forever.
	e.loudStore.KeepFor(keep)
}

func (e *Engine) startLoudness(p loudnessPlan) {
	now := time.Now()
	fail := func(err error) {
		e.loudStore.Put(meters.Failed(p.id, p.name, p.target, err.Error(), now).ForMix(p.key.mix))
		e.log.Warn("loudness monitor cannot run", "dest", p.name, "mix", p.key.mix, "err", err)
	}

	port, err := e.allocPort()
	if err != nil {
		fail(err)
		return
	}
	subName := loudnessSubPrefix + strconv.FormatInt(p.id, 10)
	if p.key.mix == meters.MixVOD {
		subName += ":" + meters.MixVOD
	}
	url, err := p.hub.Subscribe(subName, port)
	if err != nil {
		e.releasePort(port)
		fail(err)
		return
	}

	outLabel := p.compiled.OutLabel
	if p.key.mix == meters.MixVOD {
		outLabel = p.compiled.SecondOutLabel
	}
	args := meters.Args(meters.Spec{
		RelayURL:      url,
		FilterComplex: p.compiled.FilterComplex,
		OutLabel:      outLabel,
		Sink:          p.sink,
	})

	id, name, target, mix := p.id, p.name, p.target, p.key.mix
	proc := e.newMeterConsumer(relayConsumer{
		name: subName, sub: subName, kind: procname.KindLoudness, hub: p.hub, args: args,
	}, func(r io.Reader, noteMedia func()) error {
		var last time.Time
		return meters.Parse(r, func(f meters.Frame) {
			noteMedia()
			rep := meters.Observe(id, name, target, f, time.Now()).ForMix(mix)
			// Stored on every frame, published on a throttle: a browser
			// that connects between pushes still gets the current number.
			e.loudStore.Put(rep)
			if time.Since(last) < loudnessPublishInterval {
				return
			}
			last = time.Now()
			e.bus.Publish(events.TypeLoudness, rep)
		})
	})

	e.mu.Lock()
	// Shutdown may have run since this reconcile started; publishing under the
	// same lock Stop collects processes with is what keeps a late start from
	// becoming an orphan holding a UDP port.
	//
	// AND THE DESTINATION MAY HAVE GONE, which is the same hazard by a different
	// route. Re-asking loudnessPlanFor rather than testing `e.dests[p.id] != nil`
	// is deliberate: a destination that was deleted and re-created, or respecced,
	// is present under the same id but is not the thing this plan was made for.
	// The signature is what distinguishes them.
	cur, want := loudnessPlanFor(p.key, e.dests[p.id])
	if e.stopped || !want || cur.sig != p.sig {
		e.mu.Unlock()
		p.hub.Unsubscribe(subName)
		e.releasePort(port)
		return
	}
	e.loud[p.key] = &loudnessMon{proc: proc, hub: p.hub, port: port, subName: subName, sig: p.sig}
	e.mu.Unlock()

	e.loudStore.Put(meters.Starting(p.id, p.name, p.target, now).ForMix(mix))
	proc.Start()
	e.log.Info("loudness monitor started", "dest", p.name, "mix", mix,
		"target", p.target.Source, "lufs", p.target.LUFS)
}

func (e *Engine) teardownLoudness(m *loudnessMon) {
	if m == nil {
		return
	}
	if m.proc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		_ = m.proc.Stop(ctx)
		cancel()
	}
	if m.subName != "" {
		hub := m.hub
		if hub == nil {
			hub = e.hub
		}
		hub.Unsubscribe(m.subName)
	}
	if m.port != 0 {
		e.releasePort(m.port)
	}
}

// Loudness returns the latest compliance report for every monitored
// destination, for the REST snapshot a browser needs before the first push.
//
// The reports come back AGED: a verdict nothing has re-measured for
// meters.StaleAfter is returned as unknown with a reason saying so, rather than
// as the pass it was when the analyser last spoke. This is the only read path
// a stale report can reach -- the WebSocket publishes each frame as it is
// parsed, so what it carries is fresh by construction -- and it is shared by
// GET /loudness and Engine.Status, so aging it here covers the UI, the API and
// anything else that ever asks. The clock comparison stays on the server on
// purpose: Report.At is a server timestamp, and a browser judging it against
// its own clock would call every reading stale on any machine whose time is a
// minute out. See meters.StaleAfter for what #609 cost.
//
// The nil guard is for an Engine assembled field by field rather than through
// New — which is how the tests build one, and how a status snapshot could
// otherwise panic on a code path that has nothing to do with loudness.
//
// The RECEIVER guard below is a different question from that one and both are
// needed: the store check reads a field, so it dereferences before it can
// decide anything. An install with no source has no analyser to report and no
// engine to hold one. See Engine.Status.
func (e *Engine) Loudness() []meters.Report {
	if e == nil {
		return []meters.Report{}
	}
	if e.loudStore == nil {
		return []meters.Report{}
	}
	return e.loudStore.All()
}

// SetLoudnessMonitor turns the analyser tier off or back on without touching
// the ingest meter.
//
// A stopgap until settings carry a switch of their own: the tier follows
// Meters.Enabled today, and an operator who wants per-channel ingest levels but
// not one analyser per destination has nowhere else to say so.
// SetLoudnessMonitor turns the analyser tier on or off and RECONCILES EITHER
// WAY, including when the flag already holds the value being set.
//
// It used to return early on a no-op change, which reads as an obvious
// optimisation and was the whole of #612. `loudOff` is the zero value, so the
// tier is "wanted" from the moment an engine is built -- but analysers are only
// started by reconcileLoudness, and on a fresh install the one pass that runs
// it happens while destinations are still HELD, waiting for the ingest probe.
// It correctly finds nothing to measure. Nothing reconciles the tier again once
// they start, and `SetLoudnessMonitor(true)` short-circuited because the flag
// already said on.
//
// The result was an install reporting `enabled: true` with no analyser ever
// having run: GET /loudness said so, the Meters page drew the switch on, and
// nothing measured. Only toggling OFF and then ON fixed it, because the off
// transition was the only one that reached a reconcile.
//
// So the early return goes. Setting a switch to the position it already claims
// to be in must still make reality match the claim -- the optimisation assumed
// the flag fully determines the state, and it does not. A reconcile that has
// nothing to do is cheap; an operator with no loudness measurement and a
// switch insisting otherwise is not.
func (e *Engine) SetLoudnessMonitor(enabled bool) error {
	e.mu.Lock()
	e.loudOff = !enabled
	e.mu.Unlock()
	return e.Reconcile()
}

// ------------------------------------------------------------- clip capture

// clipSubName is fixed: there is at most one capture buffer.
const clipSubName = "clips"

// reconcileClips brings the rolling capture buffer into line.
//
// It reads e.downstreamHub(), the same relay every destination reads, so a clip
// is what went to air — including whichever source the failover tier had
// selected at the time. The hub identity therefore rides in the signature: a
// buffer left subscribed to a silence tier that has closed would quietly stop
// receiving and hand out an empty clip an hour later.
func (e *Engine) reconcileClips() {
	e.mu.RLock()
	on, cfg, cur, sig, stopped := e.clipOn, e.clipCfg, e.clipCap, e.clipSig, e.stopped
	e.mu.RUnlock()

	want := ""
	if on && !stopped {
		want = hashStrings([]string{
			strconv.Itoa(cfg.WindowSeconds),
			strconv.FormatInt(cfg.MaxRingBytes, 10),
			e.sourceLabel(),
		})
	}
	if (cur != nil) == (want != "") && sig == want {
		return
	}

	if cur != nil {
		e.mu.Lock()
		old, port, hub := e.clipCap, e.clipPort, e.clipHub
		e.clipCap, e.clipPort, e.clipHub, e.clipSig = nil, 0, nil, ""
		e.mu.Unlock()
		e.teardownClips(old, port, hub)
	}
	if want == "" {
		return
	}

	port, err := e.allocPort()
	if err != nil {
		e.log.Error("clip buffer: no relay port", "err", err)
		return
	}
	hub := e.downstreamHub()
	url, err := hub.Subscribe(clipSubName, port)
	if err != nil {
		e.releasePort(port)
		e.log.Error("clip buffer: relay subscription refused", "err", err)
		return
	}

	capt, err := clips.Open(e.log, cfg, url, func() {
		e.bus.Publish(events.TypeClips, nil)
	})
	if err != nil {
		hub.Unsubscribe(clipSubName)
		e.releasePort(port)
		e.log.Error("clip buffer", "err", err)
		return
	}

	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		_ = capt.Close()
		hub.Unsubscribe(clipSubName)
		e.releasePort(port)
		return
	}
	e.clipCap, e.clipPort, e.clipHub, e.clipSig = capt, port, hub, want
	e.mu.Unlock()

	e.log.Info("clip buffer started",
		"windowSeconds", cfg.WindowSeconds, "maxBytes", cfg.MaxRingBytes, "dir", cfg.Dir)
}

func (e *Engine) teardownClips(c *clips.Capturer, port int, hub *relay.Hub) {
	if c == nil {
		return
	}
	// The socket first: the hub must stop being told about a consumer before
	// the port goes back in the pool.
	if hub == nil {
		hub = e.hub
	}
	hub.Unsubscribe(clipSubName)
	_ = c.Close()
	if port != 0 {
		e.releasePort(port)
	}
	e.log.Info("clip buffer stopped")
}

// ErrClipWindowRange is SetClipBuffer refusing a window it cannot hold. The API
// answers it 400; any other SetClipBuffer error is the server's fault, not the
// request's.
var ErrClipWindowRange = errors.New("clip window out of range")

// SetClipBuffer turns the rolling capture buffer on or off and sizes its
// window.
//
// Off is the default, and deliberately so: the buffer is the one feature here
// that costs memory whether or not anybody uses it, and an upgrade must not
// silently start holding a hundred megabytes of somebody's 4K feed. Passing
// zero seconds keeps the current window.
//
// THE SWITCH IS STORED BEFORE IT IS APPLIED (app-council A14), per programme,
// so a restart restores it. Stored first and outside e.mu: a write that fails
// returns the error with memory untouched, so the switch on the page never
// claims a state the next boot will not come back in. Holding e.mu across the
// write would stall every reader of the engine on the disk.
func (e *Engine) SetClipBuffer(enabled bool, windowSeconds int) error {
	if windowSeconds > 0 &&
		(windowSeconds < clips.MinWindowSeconds || windowSeconds > clips.MaxWindowSeconds) {
		return fmt.Errorf("%w: %ds is outside %d-%d", ErrClipWindowRange,
			windowSeconds, clips.MinWindowSeconds, clips.MaxWindowSeconds)
	}
	// One change at a time: two toggles racing between the read below and the
	// write after the store could otherwise leave memory and disk disagreeing.
	e.clipSetMu.Lock()
	defer e.clipSetMu.Unlock()
	e.mu.RLock()
	cfg := e.clipCfg
	e.mu.RUnlock()
	if windowSeconds > 0 {
		cfg.WindowSeconds = windowSeconds
	}
	cfg = cfg.Normalized()
	if e.store != nil {
		if err := e.store.SetSourceClipBuffer(e.sourceID, db.SourceClipBuffer{
			Enabled: enabled, WindowSeconds: cfg.WindowSeconds,
		}); err != nil {
			return fmt.Errorf("store the clip buffer setting: %w", err)
		}
	}
	e.mu.Lock()
	e.clipCfg = cfg
	e.clipOn = enabled
	e.mu.Unlock()
	return e.Reconcile()
}

// clipCapturer is the running buffer, or an error explaining why there is none.
func (e *Engine) clipCapturer() (*clips.Capturer, error) {
	e.mu.RLock()
	c, on := e.clipCap, e.clipOn
	e.mu.RUnlock()
	if c != nil {
		return c, nil
	}
	if !on {
		return nil, fmt.Errorf("the clip buffer is switched off")
	}
	return nil, fmt.Errorf("the clip buffer is not running")
}

// Clip captures the last seconds of the stream to a file.
func (e *Engine) Clip(seconds int) (clips.Clip, error) {
	c, err := e.clipCapturer()
	if err != nil {
		return clips.Clip{}, err
	}
	if seconds <= 0 {
		seconds = c.Config().WindowSeconds
	}
	return c.Capture(time.Duration(seconds) * time.Second)
}

// Clips lists the captured clips, newest first.
//
// It reads the directory rather than the running buffer, so clips survive the
// buffer being switched off — the recordings they are stored beside do.
func (e *Engine) Clips() ([]clips.Clip, error) {
	e.requireEngine("Clips")
	return clips.List(e.clipDir())
}

// ClipUsage reports what the clips directory holds against its retention.
func (e *Engine) ClipUsage() (clips.Usage, error) {
	e.requireEngine("ClipUsage")
	if c, err := e.clipCapturer(); err == nil {
		return c.Usage()
	}
	e.mu.RLock()
	cfg := e.clipCfg
	e.mu.RUnlock()
	return clips.UsageOf(cfg)
}

// ClipPath resolves a clip name to a path a download handler can open,
// refusing anything that escapes the clips directory.
func (e *Engine) ClipPath(name string) (string, error) {
	return clips.Resolve(e.clipDir(), name)
}

// DeleteClip removes one captured clip.
func (e *Engine) DeleteClip(name string) error {
	if c, err := e.clipCapturer(); err == nil {
		return c.Delete(name)
	}
	if err := clips.Remove(e.clipDir(), name); err != nil {
		return err
	}
	e.bus.Publish(events.TypeClips, nil)
	return nil
}

func (e *Engine) clipDir() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.clipCfg.Dir
}

// ClipStatus is the buffer as the dashboard renders it: whether there is any
// history to clip, and how much.
type ClipStatus struct {
	Enabled bool `json:"enabled"`
	Running bool `json:"running"`
	// Buffer is absent when nothing is running, so the card shows "off" rather
	// than a row of zeroes that look like a stalled stream.
	Buffer *clips.Stats `json:"buffer,omitempty"`
	Dir    string       `json:"dir"`
	// WindowSeconds is the configured window whether or not the buffer runs,
	// so a page can show the window a switched-off buffer will come back with
	// (it is stored, app-council A14) rather than a guess.
	WindowSeconds int `json:"windowSeconds"`
}

// ClipBuffer reports the capture buffer's state.
//
// No engine means no capturer and no configured directory, which renders as the
// "off" card rather than a row of zeroes. See Engine.Status.
func (e *Engine) ClipBuffer() ClipStatus {
	if e == nil {
		return ClipStatus{}
	}
	e.mu.RLock()
	c, on, dir, window := e.clipCap, e.clipOn, e.clipCfg.Dir, e.clipCfg.WindowSeconds
	e.mu.RUnlock()

	st := ClipStatus{Enabled: on, Running: c != nil, Dir: dir, WindowSeconds: window}
	if c != nil {
		s := c.Stats()
		st.Buffer = &s
	}
	return st
}

// ------------------------------------------------------- realtime captions

// captionQuickExit and captionRestartLimit are the captioner's restart budget:
// a loop that ends on its own within captionQuickExit of starting is a quick
// exit, and after captionRestartLimit of them in a row captions are switched
// off with a reason.
const (
	captionQuickExit    = 30 * time.Second
	captionRestartLimit = 3
)

// captionRestartBudget counts quick self-exits in a row.
type captionRestartBudget struct{ quick int }

// exited records a self-exit after a run of ran, and reports whether the budget
// is spent.
func (b *captionRestartBudget) exited(ran time.Duration) bool {
	if ran >= captionQuickExit {
		b.quick = 0
		return false
	}
	b.quick++
	return b.quick >= captionRestartLimit
}

// captSubName is fixed: there is at most one captioner.
const captSubName = "captions"

// CaptionStatus is what the dashboard shows about realtime captioning.
type CaptionStatus struct {
	// Enabled is the operator's switch, Running whether a captioner is
	// actually up. They differ while the ingest has no audio, and after the
	// health guard has switched the feature back off.
	Enabled bool `json:"enabled"`
	Running bool `json:"running"`
	// Available reports whether it could be offered at all, and Unavailable
	// says why not.
	Available   bool   `json:"available"`
	Unavailable string `json:"unavailable,omitempty"`
	// Cost is the plain-language warning the UI must show next to the switch.
	// It lives in the transcription package so the promise the interface makes
	// cannot drift away from what the code actually does.
	Cost string `json:"cost"`
	// Warning is why captioning stopped, and survives the captioner.
	Warning string                `json:"warning,omitempty"`
	Track   int                   `json:"track"`
	Speaker string                `json:"speaker,omitempty"`
	Model   string                `json:"model,omitempty"`
	VTTPath string                `json:"vttPath,omitempty"`
	Stats   transcribe.LiveStats  `json:"stats"`
	Config  transcribe.LiveConfig `json:"config"`
}

// CaptionEvent is the payload of events.TypeCaption.
//
// Exactly one field is set per event: a caption line, or a status change. They
// share a type because they share a stream — a caption bar that goes quiet has
// to be able to say why, and a subscriber that took the lines but not the
// warning would sit on a frozen last sentence forever.
type CaptionEvent struct {
	Line   *transcribe.LiveCaption `json:"line,omitempty"`
	Status *CaptionStatus          `json:"status,omitempty"`
}

// SetTranscriber hands the engine the detected whisper.cpp, the directory its
// models live in, and the governor's nice wrapper.
//
// All three are optional. A nil *transcribe.Tools is the normal state of an
// install without whisper.cpp and must never be an error: captioning is simply
// not offered, and everything else is unaffected. A nil nice wrapper works too,
// but it is the difference between speech recognition yielding to the encoders
// and competing with them at equal priority, so the captioner logs it.
func (e *Engine) SetTranscriber(w *transcribe.Tools, modelsDir string, nice func(name string, args []string) (string, []string)) {
	if modelsDir == "" {
		modelsDir = transcribe.ModelsDir(e.cfg.DataDir)
	}
	e.mu.Lock()
	e.whisper, e.whisperDir, e.whisperNice = w, modelsDir, nice
	e.mu.Unlock()
}

// SetLiveCaptions turns realtime captioning on or off.
//
// It must not be called from the reconcile path: it ends in Reconcile, which
// takes reconcileMu and is not reentrant. The destinations drive the switch from
// inside Reconcile (see captionIntentNow), so this stays the operator's override
// for callers outside a reconcile.
//
// Off is the default and an upgrade never turns it on: this is the one job that
// takes CPU away from a live broadcast, and nobody should discover that by
// noticing dropped frames.
func (e *Engine) SetLiveCaptions(cfg transcribe.LiveConfig) error {
	cfg = cfg.Normalized()
	if err := cfg.Validate(); err != nil {
		return err
	}

	e.mu.RLock()
	w := e.whisper
	e.mu.RUnlock()
	if cfg.Enabled && !w.Available() {
		return fmt.Errorf("%s", w.Unavailable())
	}

	// A fresh opt-in clears the last refusal inside setCaptionConfig. The operator
	// has seen it and chosen to try again, possibly with a smaller model.
	if err := e.setCaptionConfig(cfg); err != nil {
		return err
	}
	return e.Reconcile()
}

// LiveCaptions reports the captioner's state for the dashboard and the API.
func (e *Engine) LiveCaptions() CaptionStatus {
	e.requireEngine("LiveCaptions")
	e.mu.RLock()
	capt, on, cfg, warn, w := e.capt, e.captOn, e.captCfg, e.captWarn, e.whisper
	vtt := e.captVTT
	e.mu.RUnlock()

	st := CaptionStatus{
		Enabled:     on,
		Running:     capt != nil && capt.Running(),
		Available:   w.Available(),
		Unavailable: w.Unavailable(),
		Cost:        transcribe.LiveCost,
		Warning:     warn,
		Track:       cfg.Track,
		Speaker:     cfg.Speaker,
		Model:       cfg.Model,
		VTTPath:     vtt.Path(),
		Config:      cfg,
	}
	if capt != nil {
		// The resolved values the captioner runs with; Config stays the
		// operator's, with an automatic track and a blank model left as chosen.
		run := capt.Config()
		st.Track, st.Speaker, st.Model = run.Track, run.Speaker, run.Model
		st.Stats = capt.Stats()
		if st.Stats.Warning != "" {
			st.Warning = st.Stats.Warning
		}
	}
	return st
}

// endedOnItsOwn reports whether the captioner still installed under the wanted
// signature has stopped running by itself.
func endedOnItsOwn(cur *transcribe.LiveCaptioner, sig, want string) bool {
	return cur != nil && want != "" && sig == want && !cur.Running()
}

// openCaptionVTT opens the sidecar file for a captioner, or returns nil when it
// cannot be opened.
func (e *Engine) openCaptionVTT(cfg transcribe.LiveConfig) *transcribe.LiveVTT {
	vttPath := cfg.VTTPath
	if vttPath == "" {
		vttPath = filepath.Join(e.play.Dir(), transcribe.LiveVTTName)
	}
	vtt, err := transcribe.OpenLiveVTT(vttPath)
	if err != nil {
		// Not fatal. Captions on the WebSocket are the feature; the file is a
		// convenience, and losing it must not cost the dashboard its captions.
		e.log.Warn("live captions: no sidecar file", "path", vttPath, "err", err)
		return nil
	}
	return vtt
}

// attachCaptionRelay takes a relay port and subscribes the captioner to the
// downstream hub on it. When that fails it has already released the port and
// reported why, and ok is false.
func (e *Engine) attachCaptionRelay() (port int, hub *relay.Hub, url string, ok bool) {
	port, err := e.allocPort()
	if err != nil {
		e.captionsFailed(fmt.Sprintf("live captions could not get a relay port: %v", err))
		return 0, nil, "", false
	}
	hub = e.downstreamHub()
	url, err = hub.Subscribe(captSubName, port)
	if err != nil {
		e.releasePort(port)
		e.captionsFailed(fmt.Sprintf("live captions could not subscribe to the relay: %v", err))
		return 0, nil, "", false
	}
	return port, hub, url, true
}

// captionerIsCurrent reports whether the captioner, if any, already matches what the intent wants, so a reconcile may
// leave it alone. The signature alone is not enough: the audio tap or the transcription loop can exit on its own and
// leave the pointer set, so a captioner that is no longer running is not current.
func captionerIsCurrent(cur *transcribe.LiveCaptioner, sig, want string) bool {
	if (cur != nil) != (want != "") || sig != want {
		return false
	}
	return cur == nil || cur.Running()
}

// resolveCaptionConfig fills in everything the operator left to the engine: the
// track the source offers (with its speaker and denoise annotations), the
// track's language, the live default model and the thread count. The result is
// what the captioner will run, and what its signature is taken from.
//
// pinned is the model the installed captioner chose for a blank model, or "".
// The default comes from the hardware hint, which a re-probe of the encoders can
// change mid-show; without the pin, that would restart a running captioner on a
// different model, or switch captions off when that model is not downloaded.
func resolveCaptionConfig(cfg transcribe.LiveConfig, choice transcribe.TrackChoice, hint transcribe.HardwareHint, pinned string) transcribe.LiveConfig {
	cfg.Track, cfg.Speaker, cfg.Denoise = choice.Track, choice.Speaker, choice.Denoise
	if cfg.Language == "" {
		cfg.Language = choice.Language
	}
	if cfg.Model == "" {
		cfg.Model = pinned
	}
	if cfg.Model == "" {
		cfg.Model = transcribe.LiveDefaultModel(hint).Name
	}
	if cfg.Threads == 0 {
		cfg.Threads = transcribe.LiveThreads(hint.CPUCores)
	}
	return cfg.Normalized()
}

// captionSig identifies a resolved caption configuration on a hub. Every field
// goes in, through its JSON form, so a change to any of them (threads, health
// budget, denoise, speaker as well as track and model) restarts the captioner,
// and nothing outside it does.
func captionSig(cfg transcribe.LiveConfig, hub string) string {
	b, err := json.Marshal(cfg)
	if err != nil {
		// LiveConfig is plain data and always marshals; a failure here would be a
		// programming error, and the %+v form still identifies the config.
		b = []byte(fmt.Sprintf("%+v", cfg))
	}
	return hashStrings([]string{string(b), hub})
}

// applyCaptionIntentNow reads what the destinations want from captions and
// applies it. A failed read keeps whatever the captioner was doing: a database
// hiccup must not stop a running captioner.
func (e *Engine) applyCaptionIntentNow() {
	if in, err := e.captionIntentNow(); err != nil {
		e.log.Warn("live captions: could not read the destinations; keeping the current captioner", "err", err)
	} else {
		e.applyCaptionIntent(in)
		e.useCaptionPolicy(in.policy)
		e.syncCaptionRoute(in.targets)
		e.syncCaptionPosters(in.posts)
	}
}

// captionRunCtx is the context a captioner starts under: the engine's own, or a
// background one when the engine has none.
func (e *Engine) captionRunCtx() context.Context {
	if e.ctx == nil {
		return context.Background()
	}
	return e.ctx
}

// captionWant is the configuration a captioner runs from, and its signature,
// when captions are wanted at all. Otherwise the configuration is returned as
// given and the signature is empty.
func (e *Engine) captionWant(cfg transcribe.LiveConfig, choice transcribe.TrackChoice, pinned string, wanted bool) (transcribe.LiveConfig, string) {
	if !wanted {
		return cfg, ""
	}
	cfg = resolveCaptionConfig(cfg, choice, transcribe.HintFromTools(e.tools), pinned)
	return cfg, captionSig(cfg, e.sourceLabel())
}

// noteCaptionExit logs a captioner that stopped on its own, unless the restart
// budget is spent and it is going to be given up instead.
func (e *Engine) noteCaptionExit(giveUp bool, ran time.Duration) {
	if !giveUp {
		e.log.Warn("live captions stopped on their own; starting them again", "ran", ran)
	}
}

// abandonCaptionStart gives back what a captioner that could not be built or
// started had taken, and reports why.
func (e *Engine) abandonCaptionStart(hub *relay.Hub, port int, vtt *transcribe.LiveVTT, reason string) {
	hub.Unsubscribe(captSubName)
	e.releasePort(port)
	_ = vtt.Close()
	e.captionsFailed(reason)
}

// reconcileCaptions brings the captioner into line with the switch.
//
// Like the clip buffer it reads e.downstreamHub(), so the captions describe
// what actually went to air, and the hub identity rides in the signature: a
// captioner left subscribed to a silence tier that has closed would quietly
// caption nothing forever.
//
// Nothing here can fail a reconcile. A missing model, a port that will not
// allocate and a tap that will not start are all worth a warning the operator
// can read and nothing more — a destination must never be held back because
// speech recognition could not start.
func (e *Engine) reconcileCaptions() {
	// The destinations decide whether captions are wanted and which track they
	// use. They are read first so the snapshot below sees the decision. A failed
	// read keeps whatever the captioner was doing: a database hiccup must not
	// stop a running captioner.
	e.applyCaptionIntentNow()

	e.mu.RLock()
	on, cfg, cur, sig, stopped := e.captOn, e.captCfg, e.capt, e.captSig, e.stopped
	pinned := ""
	if cur != nil {
		pinned = e.captAutoModel
	}
	whisper, modelsDir, nice := e.whisper, e.whisperDir, e.whisperNice
	e.mu.RUnlock()

	choice, haveTrack := transcribe.LiveTrack(e.effectiveSource(), cfg.Track)

	// cfg is the operator's configuration until here, and the resolved one the
	// captioner runs from here on. e.captCfg keeps the operator's: an automatic
	// track must stay automatic, so a later source change can pick another one.
	autoModel := cfg.Model == ""
	cfg, want := e.captionWant(cfg, choice, pinned, on && !stopped && whisper.Available() && haveTrack)
	if captionerIsCurrent(cur, sig, want) {
		return
	}

	// A captioner that is still installed with the wanted signature but no longer
	// running ended on its own: the tap or the relay went away, or whisper
	// crashed. It is rebuilt, but only within the restart budget, measured on the
	// captioner's own clock so a reconcile that comes late does not make a quick
	// death look like a long run.
	giveUp := false
	if endedOnItsOwn(cur, sig, want) {
		ran, _ := cur.RanFor()
		e.mu.Lock()
		giveUp = e.captBudget.exited(ran)
		e.mu.Unlock()
		e.noteCaptionExit(giveUp, ran)
	}

	if cur != nil {
		e.mu.Lock()
		old, port, hub, vtt := e.capt, e.captPort, e.captHub, e.captVTT
		e.capt, e.captPort, e.captHub, e.captVTT, e.captSig = nil, 0, nil, nil, ""
		e.mu.Unlock()
		e.teardownCaptions(old, port, hub, vtt)
	}
	if giveUp {
		e.captionsFailed(fmt.Sprintf("live captions stopped on their own %d times in a row, each within %s of starting, "+
			"so they were switched off; check the audio source and turn them on again", captionRestartLimit, captionQuickExit))
		return
	}
	if want == "" {
		// Something was torn down, or this return would have been the early one
		// above. Say so, or a dashboard keeps showing a captioner that is gone.
		e.publishCaptionStatus()
		return
	}

	modelPath, err := transcribe.ResolveModel(modelsDir, cfg.Model)
	if err != nil {
		e.captionsFailed(fmt.Sprintf("live captions need the %s model: %v", cfg.Model, err))
		return
	}

	port, hub, url, ok := e.attachCaptionRelay()
	if !ok {
		return
	}

	// The sidecar lands in the playout directory by default so it sits beside
	// the HLS window it describes. It is a growing WebVTT file, not a
	// conformant HLS subtitle rendition — see transcribe.LiveVTT. The playout
	// handler serves it, and the public player polls it and places each cue on
	// the picture through the epoch the file names.
	vtt := e.openCaptionVTT(cfg)

	// One route per captioner. It is closed on every path that does not hand it
	// to e.captRoute, so a run that never starts leaves no timer behind.
	route := captions.NewCueRouter(captionSink{e: e}, nil, nil)
	route.SetTargets(e.captionTargets())
	routeHeld := false
	defer func() {
		if !routeHeld {
			route.Close()
		}
	}()
	// The cue log lives as long as this captioner, like the route: it is
	// handed to e.captLog with it, and closed on every path that does not.
	cueLog := e.openCueLog()
	burn := e.openBurnWriter()
	logHeld := false
	defer func() {
		if !logHeld {
			_ = cueLog.Close()
			_ = burn.Close()
		}
	}()
	fan := e.captionFanout(
		func(c transcribe.LiveCaption) {
			e.bus.Publish(events.TypeCaption, CaptionEvent{Line: &c})
		},
		e.captionSidecar(vtt, cueLog, burn),
		route,
	)

	var capt *transcribe.LiveCaptioner
	capt, err = transcribe.NewLiveCaptioner(e.log, e.tools, whisper, cfg,
		transcribe.WithLiveNice(nice),
		transcribe.WithLiveEmit(fan.Emit),
		transcribe.WithLiveDegrade(e.onCaptionsDegraded),
		// capt is assigned before Start, so the hook always sees it.
		transcribe.WithLiveExit(func() { go e.onCaptionerExited(capt) }),
	)
	if err != nil {
		e.abandonCaptionStart(hub, port, vtt, err.Error())
		return
	}

	if err := capt.Start(e.captionRunCtx(), url, modelPath, transcribe.LiveWorkDir(e.cfg.DataDir)); err != nil {
		e.abandonCaptionStart(hub, port, vtt, err.Error())
		return
	}

	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		e.teardownCaptions(capt, port, hub, vtt)
		return
	}
	e.capt, e.captPort, e.captHub, e.captVTT, e.captSig = capt, port, hub, vtt, want
	e.captAutoModel = ""
	if autoModel {
		e.captAutoModel = cfg.Model
	}
	e.captRoute = route
	routeHeld = true
	e.captLog, e.captBurn = cueLog, burn
	logHeld = true
	e.mu.Unlock()
	if !capt.Running() {
		// The loop ended before the captioner was installed, so the exit hook
		// found nothing to act on. Act on it now.
		e.onCaptionerExited(capt)
	}

	// Warn, not Info. This is the one thing in the pipeline that takes CPU away
	// from the encoders, and an operator reading the log after a stutter should
	// find it without looking.
	e.log.Warn("live captions started: speech recognition now competes with the encoders for CPU",
		"track", cfg.Track, "speaker", cfg.Speaker, "model", cfg.Model,
		"threads", cfg.Threads, "niced", nice != nil)
	e.publishCaptionStatus()
}

// onCaptionerExited runs when a captioner's loop has ended. If it is still the
// installed captioner and captions are still wanted, it ended on its own: the
// status goes out at once, so the dashboard stops showing it running, and a
// reconcile is asked for, which rebuilds it within the restart budget. A
// captioner that was torn down (the pointer already moved on), stopped with the
// engine, or switched off by the health guard needs neither.
func (e *Engine) onCaptionerExited(c *transcribe.LiveCaptioner) {
	e.mu.RLock()
	current := c != nil && e.capt == c && e.captOn && !e.stopped
	wake := e.captWake
	e.mu.RUnlock()
	if !current {
		return
	}
	e.publishCaptionStatus()
	if wake != nil {
		wake()
		return
	}
	go func() {
		if err := e.Reconcile(); err != nil {
			e.log.Error("live captions: reconcile after the captioner stopped", "err", err)
		}
	}()
}

// captionsFailed records a reason captioning could not start, switches the
// operator's flag back off and says so.
//
// Off rather than "keep retrying every reconcile": the failures that get here —
// no model, no port, no tap — do not fix themselves, and a captioner that
// re-attempts a doomed whisper start on every settings change is a background
// CPU cost with nothing to show for it.
func (e *Engine) captionsFailed(reason string) {
	e.mu.Lock()
	e.captOn, e.captCfg.Enabled, e.captWarn = false, false, reason
	e.mu.Unlock()
	e.log.Error("live captions could not start", "reason", reason)
	e.publishCaptionStatus()
}

// onCaptionsDegraded is the health guard firing: the machine could not caption
// and stream at the same time.
//
// The switch goes back OFF rather than the captioner being left to limp. The
// operator has to opt in again, which is the correct shape for a feature whose
// failure mode is stealing CPU from a live broadcast — and it makes the state
// machine honest, because "enabled but not running" then only ever means "no
// audio yet".
func (e *Engine) onCaptionsDegraded(reason string) {
	e.mu.Lock()
	e.captOn, e.captCfg.Enabled, e.captWarn = false, false, reason
	e.mu.Unlock()
	e.log.Error("live captions stopped to protect the stream", "reason", reason)
	e.publishCaptionStatus()
	// From a goroutine: this fires on the captioner's own goroutine and the
	// teardown reconcile waits for that goroutine to finish.
	go func() {
		if err := e.Reconcile(); err != nil {
			e.log.Error("live captions: reconcile after degrade", "err", err)
		}
	}()
}

func (e *Engine) publishCaptionStatus() {
	st := e.LiveCaptions()
	e.bus.Publish(events.TypeCaption, CaptionEvent{Status: &st})
}

func (e *Engine) teardownCaptions(c *transcribe.LiveCaptioner, port int, hub *relay.Hub, vtt *transcribe.LiveVTT) {
	// The route goes first: no delayed caption may be delivered for a captioner
	// that is already stopping.
	e.mu.Lock()
	route, cueLog, burn := e.captRoute, e.captLog, e.captBurn
	e.captRoute, e.captLog, e.captBurn = nil, nil, nil
	e.mu.Unlock()
	if route != nil {
		route.Close()
	}
	// The burn file is left empty, not removed: a tier burning captions in
	// keeps reading it, and drawtext stops on a missing file.
	defer func() { _ = cueLog.Close(); _ = burn.Close() }()
	if c == nil {
		_ = vtt.Close()
		return
	}
	// The subscription first, so the hub stops forwarding before the port goes
	// back in the pool and the allocator hands it to somebody else.
	if hub == nil {
		hub = e.hub
	}
	hub.Unsubscribe(captSubName)
	c.Stop()
	_ = vtt.Close()
	if port != 0 {
		e.releasePort(port)
	}
	e.log.Info("live captions stopped")
}

// MeterInterval is the metering throttle the engine is applying, or zero before
// one has been set. It is the same value that gates the levels WebSocket frames.
func (e *Engine) MeterInterval() time.Duration {
	if e == nil {
		return 0
	}
	return time.Duration(e.meterInterval.Load())
}

// LevelsFrame is a metering snapshot as the bus carries it: the readings, and
// the programme they were measured on.
//
// Every engine publishes onto the one bus and /ws relays all of it, so a levels
// frame that did not say whose it was got drawn over whichever programme the
// console had selected -- a two-track programme's frame blanking tracks 3 and 4
// of a four-track one. Source mirrors status.source.id/name, the accessor the
// console already scopes status by. Levels is embedded so peak and rms stay at
// the top level, where every existing client reads them.
type LevelsFrame struct {
	ffmpeg.Levels
	Source ProgrammeRef `json:"source"`
}

// ProgrammeRef names the programme a frame belongs to.
type ProgrammeRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Levels returns the most recent metering frame, or an empty one and the zero
// time when there is no engine to have measured anything. See Engine.Status.
func (e *Engine) Levels() (ffmpeg.Levels, time.Time) {
	if e == nil {
		return ffmpeg.Levels{}, time.Time{}
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.levels, e.levelsAt
}

// ------------------------------------------------------- alerts & schedules

const (
	// alertSweep is how often the pipeline is judged. Close to the stats loop's
	// cadence on purpose: the thresholds are measured in tens of seconds, so
	// anything faster only costs snapshots.
	alertSweep = 2 * time.Second
	// alertDiskEvery throttles the free-space reading, which is the only part
	// of a snapshot that touches the database and the filesystem.
	alertDiskEvery = 30 * time.Second
	// alertLevelsFresh is how old a metering frame may be before its peaks stop
	// counting. A stale frame would keep reporting the last loud moment before
	// the ingest went away.
	alertLevelsFresh = 5 * time.Second
	// eventSchedule announces that a schedule acted, so a browser can refresh
	// rather than wonder why a destination it did not touch just came up.
	eventSchedule events.Type = "schedule"
)

// Alerts exposes the notifier so the API can report its counters and send a
// test message. Nil on an Engine assembled field by field, which is how the
// tests build one, and nil when there is no engine at all.
//
// Those two nils were never the same statement — the doc line above describes
// the FIELD, and reading it as a nil-receiver guarantee is how this method got
// called on a nil engine in the first place. See Engine.Status.
//
// The callers already handle a nil notifier and must keep doing so: Stats and
// Publish are nil-receiver safe, so the meta page reports empty counters, while
// the test-send route refuses with a 503 rather than reporting "sent" for a
// webhook nobody sent.
func (e *Engine) Alerts() *alerts.Notifier {
	if e == nil {
		return nil
	}
	return e.alerter
}

// SetAlertRetry hands the engine the install-wide alert delivery budget.
//
// A setter on the Engine rather than the manager reaching through Alerts() into
// the notifier, and that is the point rather than tidiness: the manager applies
// four install-wide settings to an engine and three of them were `eng.SetX`
// while this one was `eng.Alerts().SetRetry`. The odd one out is the one that
// gets left out of a list, and a settings push that has to know which of an
// engine's sub-objects owns which value cannot be written as one uniform block.
// Now it can. See engineSettings in manager.go.
//
// The remembered copy is what AlertRetry answers with. alerts.Notifier keeps
// the authoritative value -- it is what a delivery actually reads -- but it
// keeps it unexported and in another package, so without this field there is no
// way to observe from the outside that the budget ever arrived, and a settings
// push that silently skipped an engine would look exactly like one that worked.
//
// Zero and negative are ignored rather than stored, matching
// alerts.Notifier.SetRetry: "never set" leaves the alerts package default in
// place and must not overwrite a budget already applied.
func (e *Engine) SetAlertRetry(attempts int) {
	if e == nil || attempts <= 0 {
		return
	}
	e.mu.Lock()
	e.alertAttempts = attempts
	e.mu.Unlock()
	e.Alerts().SetRetry(attempts)
}

// AlertRetry is the delivery budget this engine was given, or zero when the
// operator never set one and the alerts package default is in force.
func (e *Engine) AlertRetry() int {
	if e == nil {
		return 0
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.alertAttempts
}

// Hooks exposes the dispatcher so the API can report its counters, list recent
// deliveries and send a test. Nil when no dispatcher was wired.
//
// IT TAKES THE LOCK, and every read of e.hooks goes through it. SetHooks writes
// under e.mu and three readers did not take it -- observeLoop twice and
// destinations.go once -- which the race detector caught the moment
// Manager.applyEngineSettings started pushing settings to RUNNING engines
// rather than only to ones being created. The write was always guarded; the
// reads were always not, and nothing exercised them concurrently before.
//
// A field read directly in one place and through an accessor in another is the
// shape that produced this: the accessor is where somebody would add the lock,
// so the direct reads never got it. There is one spelling now.
func (e *Engine) Hooks() *hooks.Dispatcher {
	e.requireEngine("Hooks")
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.hooks
}

// SetHooks attaches the shared dispatcher.
//
// A setter rather than a New parameter, matching SetTranscriber: engines are
// created whenever a source is added, long after main built the dispatcher, and
// a programme whose hooks silently never fire is a bug nobody reports.
func (e *Engine) SetHooks(d *hooks.Dispatcher) {
	e.mu.Lock()
	e.hooks = d
	e.mu.Unlock()
}

// LifecycleObserver is told about the same UP/DOWN edges the webhook dispatcher
// receives, so something outside this package can decide when a PLATFORM's
// broadcast goes live and when it ends.
//
// WHY AN OBSERVER AND NOT A CALL IN startDest/teardownDest, because that is the
// first question anybody reading this will have and both answers are facts
// about other people's code rather than preferences:
//
//   - startDest cannot work. YouTube refuses transition(status=live) with
//     errorStreamInactive until data is arriving at the bound ingest, and
//     proc.Start() is the LAST statement of startDest -- not one byte has left
//     the box. Succeeding would need a wait-for-ingest loop sitting between an
//     operator pressing a button and anything reaching a viewer, which is
//     exactly what multitrackDeadline's comment forbids.
//   - teardownDest cannot be trusted. It fires on a COMMAND-LINE CHANGE, not
//     only on a stop -- its own noteReload says "its command line changed, or
//     it was disabled or removed". Ending a broadcast there would mean that
//     nudging a bitrate ends the show and creates a new watch URL mid-stream,
//     which is what every destination edit does.
//
// The edge, by contrast, already distinguishes them: a torn-down-and-restarted
// destination crosses no edge at all, because the DOWN direction has a 10s
// dwell (hooks.DefaultDestinationDownAfter) and one reconcile completes well
// inside it.
type LifecycleObserver interface {
	// Observe receives one edge the observeLoop derived.
	//
	// IT MUST NOT BLOCK. This is called from observeLoop, which is the same
	// goroutine that raises every alert and publishes every webhook for this
	// programme, on a 2s tick. An implementation enqueues and returns: no HTTP,
	// no database write, no engine lock, no sleep. A full queue must DROP the
	// event rather than wait -- which is safe precisely because the event is
	// only a WAKEUP, and the durable answer is re-derived from the destination
	// row by a sweep that runs anyway.
	Observe(ev hooks.Event)
	// Wanted reports whether any destination currently needs these edges, and
	// must be cheap enough to call on every 2s tick -- a cached atomic, not a
	// query.
	//
	// It exists to keep a promise observeLoop makes in as many words: an install
	// with no alert rule and no webhook pays for two cached lookups and nothing
	// else, no status snapshot and no disk read. Wiring a coordinator that
	// always answered true would quietly repeal that for every install on
	// earth, including the ones with no lifecycle platform configured at all.
	Wanted() bool
}

// SetLifecycle attaches the broadcast-lifecycle coordinator.
//
// A setter rather than a New parameter, for SetHooks' reason: engines are
// created whenever a source is added, long after main built the coordinator,
// and a programme whose broadcasts silently never go live is a bug nobody
// reports -- they report "YouTube says starting soon", days later, about a show
// that has already been and gone.
func (e *Engine) SetLifecycle(o LifecycleObserver) {
	e.mu.Lock()
	e.lifecycle = o
	e.mu.Unlock()
}

// lifecycleWanted is the nil-safe read of the observer's own gate, in the shape
// hooks.Dispatcher.HasHooks uses: the nil check lives here rather than at the
// call site, because a guard written at the call site is the one that diverges
// from its sibling the next time somebody adds a consumer.
func (e *Engine) lifecycleWanted() bool {
	o := e.lifecycleObserver()
	return o != nil && o.Wanted()
}

// lifecycleObserver reads the field under the lock, so observeLoop never touches
// it directly. SetLifecycle can land at any moment -- the manager pushes it into
// every engine when the API server is built, and into engines created later by
// Sync -- and an unsynchronised read of an interface field is a data race the
// detector finds only when the timing happens to line up.
func (e *Engine) lifecycleObserver() LifecycleObserver {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.lifecycle
}

// scheduleActuator is how the scheduler reaches the enable/disable path.
//
// Deliberately hair-thin: a schedule writes exactly the intent a human writes
// and then asks for a reconcile, so a scheduled start and a clicked one are the
// same code and cannot drift apart.
type scheduleActuator struct{ m *Manager }

// PrepareStarts implements scheduler.StartPreparer: the runner calls it once
// with every destination a start schedule is about to enable, before the first
// flag is written. See Manager.SetStartPrep.
func (a scheduleActuator) PrepareStarts(ids []int64) (release func()) {
	if prep := a.m.startPrep.Load(); prep != nil {
		return (*prep)(ids)
	}
	return func() {
		// No prep hook is installed, so there is nothing to release.
	}
}

func (a scheduleActuator) SetDestinationEnabled(id int64, enabled bool) error {
	return a.m.store.SetDestinationEnabled(id, enabled)
}

// SetPlaylistEnabled flips the playlist's stored intent, exactly as the settings
// endpoint does. Read-modify-write rather than a targeted UPDATE because the
// settings are one JSON document, so there is no such thing as writing a single
// field of them.
//
// IT VALIDATES BEFORE IT WRITES, and that is the whole of this function's
// safety. The validation now lives in db.UpdateSettings rather than here, but
// the reason it has to happen is unchanged: PutSettings does not validate — it
// marshals and inserts — while handlePutSettings calls Settings.Validate first.
// So a scheduled write is the one path that could store a document the API
// layer would have refused, and on a DEFAULT INSTALL it would: the playlist
// ships disabled with no items, and "enabled with no items" is a state Validate
// rejects by name.
//
// Left unvalidated, an overnight playlist.start would store that document and
// every later PUT /settings would answer 400 for a reason the operator did not
// cause and cannot see — locking them out of every unrelated setting until
// somebody edited the database. That is the same shape as the settings lockout
// the previous sub-project had to fix, arriving by a different door.
//
// Going through db.UpdateSettings is also what stops a scheduled flip landing
// on top of a concurrent PUT /settings and discarding it wholesale: this runs
// in the engine and cannot reach the API server's own settings mutex, so the
// store is the only place the two can be serialised.
//
// The error is returned rather than swallowed so the runner leaves the
// occurrence unhandled and the run log carries the reason.
func (a scheduleActuator) SetPlaylistEnabled(enabled bool) error {
	_, err := a.m.store.UpdateSettings(func(s *db.Settings) error {
		if s.Failover.Playlist.Enabled == enabled {
			// Already there, so there is nothing to write and nothing to
			// validate. An overlapping schedule, or a restart inside a window,
			// arrives here every occurrence, and this is what makes that free
			// rather than a re-validate and a re-write of the whole document.
			//
			// It is also what keeps it from becoming an ERROR: without this
			// branch, a stored document that is invalid for some unrelated
			// reason would fail Validate on the way through, and a schedule
			// asking for a state the install is already in would report a
			// failure, stay unhandled and retry until its grace window ran out.
			// See db.ErrSettingsUnchanged.
			return db.ErrSettingsUnchanged
		}
		s.Failover.Playlist.Enabled = enabled
		return nil
	})
	var invalid db.InvalidSettingsError
	if errors.As(err, &invalid) {
		return fmt.Errorf("a scheduled playlist change would leave the settings "+
			"invalid, so nothing was written: %w", err)
	}
	return err
}

func (a scheduleActuator) ListDestinationIDs() ([]int64, error) {
	rows, err := a.m.store.ListDestinations()
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func (a scheduleActuator) Reconcile() error { return a.m.Reconcile() }

// onSchedule publishes the fact that a timetable moved something. A dashboard
// that shows a destination coming up with no explanation is how an operator
// concludes the server has a mind of its own.
func (m *Manager) onSchedule(r scheduler.Result) {
	m.bus.Publish(eventSchedule, r)
}

// observeWanted reports whether a sweep is worth building.
//
// Extracted so the gate is testable without an engine. The failure it guards is
// silent: this loop used to skip everything when no ALERT rules existed, and a
// hook is a second consumer of the same snapshot, so an install with hooks and
// no alert rules would have observed nothing at all.
//
// THE THIRD BOOL IS THE SAME BUG A THIRD TIME, and it costs more than the first
// two did. The broadcast-lifecycle coordinator consumes these edges; leave it
// out of this gate and an install with no alert rules and no webhooks -- which
// is a default install -- takes the `continue` below on every sweep. No
// snapshot is built, so hookWatch never observes, so no edgeState ever
// advances, so no UP or DOWN edge is ever crossed, so Observe is never called.
// The visible result is not an error anywhere: it is every YouTube broadcast on
// that box sitting in "testing" for ever while the watch page says "starting
// soon" and the stream itself is perfectly healthy.
//
// AND A FOURTH TIME, for the stream timeline (A13). The notifier records the
// timeline subset of every event it is handed, but it is only handed events
// from a sweep, and a default install never swept: /api/v1/timeline stayed
// empty through restarts, falling-behind and ingest loss, and filled the moment
// an alert rule happened to exist. A recorder is a consumer like the other
// three, so it opens the gate on its own.
func observeWanted(alertRules, hookRules, lifecycleWanted, timeline bool) bool {
	return alertRules || hookRules || lifecycleWanted || timeline
}

// sweepWanted is the gate observeLoop asks, with every consumer it knows of.
//
// A method rather than four arguments at the call site because the last three
// bugs were all the call site forgetting an input; the table test above cannot
// see that, and TestSweepWantedForTheTimelineAlone tests this instead.
//
// A CONSEQUENCE, KEPT ON PURPOSE AND DOCUMENTED (docs/MONITORING.md, "A rule
// hears transitions that happen after it is saved"). With a recorder, every
// install sweeps, so the watcher sees a condition start even when no rule
// exists. An alert rule added while that condition lasts is not told it started,
// because the watcher raises an event once, at the transition. Before the
// timeline opened the gate, an install with no rule never swept, so its first
// rule happened to meet a fresh watcher and hear an outage already in progress.
// An install that already had one rule never had that, so the behaviour is
// now the same for every install. Replaying in-progress conditions to a new
// rule would need a delivery aimed at that one rule. The notifier fans every
// event out to every matching rule, so a plain re-publish would alert the
// existing rules a second time about an outage they were already told of.
// The timeline is the record of what started before a rule existed.
func (e *Engine) sweepWanted() bool {
	// An open events-API connection is a consumer like the other four: with
	// nobody else listening it is the only reason to derive edges at all, and
	// a stream that showed nothing on an install with no hooks and no rules
	// would look broken exactly when somebody is first trying it.
	return observeWanted(e.alerter.HasRules(), e.Hooks().HasHooks(), e.lifecycleWanted(),
		e.alerter.HasRecorder()) || e.Stream().HasSubscribers()
}

// observeLoop samples the pipeline and hands each snapshot to BOTH watchers.
//
// They answer different questions -- "is this an incident worth waking
// somebody" against "did this transition happen" -- and so cross different
// edges at different times: a destination failing raises a hook at 10s and an
// alert at 20s. Deriving the second set from a second sampler would mean two
// Status() calls at two cadences that could disagree about what they saw.
//
// One sweep raises every alert rather than a Publish call scattered through the
// reconcile, because everything worth alerting on is a TRANSITION — "has been
// down for twenty seconds", "is out of tolerance again" — and a transition
// needs somewhere to remember the previous state. Sweeping also guarantees an
// alert is never raised while e.mu is held by the thing it is about.
func (e *Engine) observeLoop(ctx context.Context) {
	// THIS GUARD GATES ALL THREE CONSUMERS, including the two that have nothing
	// to do with alerting. Production always builds both watchers together (see
	// New), so on a real install it only ever means "this engine was never
	// started". An Engine assembled field by field -- which is how the tests
	// build one -- with a lifecycle observer and no alerter observes NOTHING,
	// and that is the existing contract rather than a new bug: a test that
	// wires a coordinator to a hand-built engine and waits for an edge will
	// wait for ever.
	if e.alerter == nil || e.alertWatch == nil {
		return
	}
	tick := time.NewTicker(alertSweep)
	defer tick.Stop()

	state := observeState{firstRx: true}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			e.observeTick(now, e.hub.RxBytes(), &state)
		}
	}
}

// observeState is what one observe sweep remembers for the next.
type observeState struct {
	lastRx   uint64
	firstRx  bool
	disk     alerts.DiskState
	diskAt   time.Time
	haveDisk bool
}

// observeTick is one sweep of observeLoop, taking the hub's byte counter as an
// argument so a test drives exactly the path the loop does: it is what wires the
// stop-on-ingest-loss step to the loop at all.
//
// The status snapshot is taken at most ONCE per sweep and shared by the
// fallback and the alert/edge consumers; it is taken lazily, so a sweep nobody
// wants still pays for nothing.
func (e *Engine) observeTick(now time.Time, rx uint64, o *observeState) {
	// Liveness from bytes on the hub, not from process state: an SRT or RTMP
	// listener sits in "running" for as long as it waits for a publisher, which
	// is a different question from "is the source arriving".
	live := !o.firstRx && rx > o.lastRx
	o.lastRx, o.firstRx = rx, false
	e.lossRx.Store(rx)

	var (
		st   Status
		have bool
	)
	status := func() Status {
		if !have {
			if e.sweepStatus != nil {
				st, have = e.sweepStatus(), true
			} else {
				st, have = e.Status(), true
			}
		}
		return st
	}

	// The stop-on-ingest-loss fallback steps on the SAME `live` the alert
	// watcher judges below, before the sweepWanted gate: it is its own
	// consumer, and an install with only this switched on must still be
	// watched. It does nothing unless armed. See autostop.go.
	e.sweepIngestLossWith(now, live, func() []DestStatus { return status().Destinations })

	// A server with no consumer at all -- no alert rule, no hook, no
	// lifecycle platform, no timeline recorder -- pays for the cached
	// lookups and nothing else: no status snapshot, no queries, no
	// disk read. Adding the first one starts the timers from that
	// moment, which is the only honest thing it could do.
	//
	// An engine built with a store always has the timeline recorder,
	// so in production the sweep now always runs: one status
	// snapshot per alertSweep, and the disk read on its own
	// alertDiskEvery cadence below. That is the price of a timeline
	// that records without an alert rule having to exist first.
	//
	// e.hooks may be nil; HasHooks is nil-safe, the same discipline
	// alerts.Notifier and transcribe.Tools use. Guarding at the call
	// site instead is what makes the two diverge.
	if !e.sweepWanted() {
		o.haveDisk = false
		return
	}

	if !o.haveDisk || now.Sub(o.diskAt) >= alertDiskEvery {
		o.disk, o.haveDisk, o.diskAt = e.diskState(), true, now
	}
	snap := e.alertSnapshotFrom(status(), now, live)
	snap.Disk = o.disk
	e.observeAlerts(snap)
	e.observeEdges(snap)
}

// observeAlerts is one sweep of the alert watcher: stamp it with this
// programme, judge the snapshot, publish what changed. It returns what it
// published.
//
// Its own function so a test drives the path observeLoop drives. The stamp is
// the line that makes a two-programme install's alerts say WHICH programme;
// without it every engine's watcher is unscoped, writing key "ingest" and
// title "Ingest lost" for every studio alike.
func (e *Engine) observeAlerts(snap alerts.Snapshot) []alerts.Event {
	// Re-stamped every sweep, for the reason hookWatch is in observeLoop: the
	// source row is named after the engine is built.
	e.alertWatch.SetSource(alerts.SourceRef{ID: e.sourceID, Name: e.SourceName()})
	return e.publishAlerts(e.alertWatch.Observe(snap))
}

// publishAlerts hands one sweep's events to this engine's notifier, less any
// install-wide edge another engine has already published, and returns what
// it handed on. See alerts.InstallGate.
func (e *Engine) publishAlerts(evs []alerts.Event) []alerts.Event {
	e.mu.RLock()
	gate := e.alertGate
	e.mu.RUnlock()
	var out []alerts.Event
	for _, ev := range evs {
		if gate.Admit(e, ev) {
			e.alerter.Publish(ev)
			out = append(out, ev)
		}
	}
	return out
}

// releaseAlertGate withdraws this engine's claims on the shared gate.
func (e *Engine) releaseAlertGate() {
	e.mu.RLock()
	gate := e.alertGate
	e.mu.RUnlock()
	gate.Release(e)
}

// SetFacebookCaptions opens or closes the provisional facebook_sei caption path
// for this engine. The manager sets it on every engine from the one value main
// read at startup.
func (e *Engine) SetFacebookCaptions(open bool) { e.facebookCaptions.Store(open) }

// SetAlertGate attaches the install's shared gate. A setter for the reason
// SetHooks is one: engines are built whenever a source is added.
func (e *Engine) SetAlertGate(g *alerts.InstallGate) {
	e.mu.Lock()
	e.alertGate = g
	e.mu.Unlock()
}

// alertSnapshot flattens the status snapshot into the shape the watcher judges.
// Nothing secret crosses this boundary: a destination contributes its name,
// platform and error, never its URL or stream key.
func (e *Engine) alertSnapshot(now time.Time, ingestLive bool) alerts.Snapshot {
	return e.alertSnapshotFrom(e.Status(), now, ingestLive)
}

// alertSnapshotFrom is alertSnapshot over a status the caller already took, so
// one sweep reads it once.
func (e *Engine) alertSnapshotFrom(st Status, now time.Time, ingestLive bool) alerts.Snapshot {
	// Configured as Status decided it, not as "has an ingest process": an SRT
	// source has an ingest and no child. See ingestConfigured.
	snap := alerts.Snapshot{At: now, IngestLive: ingestLive, IngestConfigured: st.ingestConfigured}
	if st.Ingest != nil {
		snap.IngestError = st.Ingest.LastError
	}
	for _, d := range st.Destinations {
		snap.Destinations = append(snap.Destinations, d.AlertState())
	}
	if st.Failover != nil {
		snap.Failover = &alerts.FailoverState{
			Active:   string(st.Failover.Active),
			Reason:   st.Failover.Reason,
			Switches: st.Failover.Switches,
		}
	}
	for _, r := range st.Loudness {
		// The alert watcher keys its state by destination, and a VOD mix is
		// judged for the archive, not for the platform's live normaliser, so
		// its verdict is not an alert. It stays on the Meters page.
		if r.Mix == meters.MixVOD {
			continue
		}
		// Only a fail, and only from an analyser that is working: a broken
		// meter is a measurement problem, and reporting it as a loudness
		// failure would send somebody to remix a stream that is fine.
		if r.Error != "" {
			continue
		}
		snap.Loudness = append(snap.Loudness, alerts.LoudnessState{
			ID: r.DestinationID, Name: r.Destination,
			Failed: r.Verdict == meters.VerdictFail,
			Reason: r.Reason, LUFS: r.IntegratedLUFS, Target: r.Target.LUFS,
		})
	}
	if levels, at := e.Levels(); !at.IsZero() && now.Sub(at) < alertLevelsFresh {
		for t, chans := range levels.Peak {
			for c, peak := range chans {
				// One-based, matching how tracks and channels are numbered
				// everywhere the operator sees them.
				snap.Peaks = append(snap.Peaks, alerts.PeakState{
					Track: t + 1, Channel: c + 1, PeakDB: peak,
				})
			}
		}
	}
	return snap
}

// diskState reads the recordings volume. Kept separate because it is the one
// part of a snapshot that costs a query and a syscall.
func (e *Engine) diskState() alerts.DiskState {
	if e.recman == nil {
		return alerts.DiskState{}
	}
	u, err := e.recman.Usage()
	if err != nil {
		// An unreadable volume is not a full one. Reporting zero bytes free
		// would fire a critical alert every thirty seconds for a database that
		// is merely busy.
		return alerts.DiskState{}
	}
	return alerts.DiskState{
		FreeBytes: u.FreeBytes, TotalBytes: u.TotalBytes,
		Halted: u.Storage.Halted, Reason: u.Storage.Reason,
	}
}

// RestartRendition cycles one shared encode without touching anything else.
//
// Its destinations ride the gap out rather than being restarted with it: their
// input is a UDP socket on the rendition's hub, which the restart never closes,
// so FFmpeg simply sees a pause in the datagrams — the same thing it already
// survives every time the ingest reconnects.
func (e *Engine) RestartRendition(id int64) error {
	e.mu.RLock()
	r := e.rends[id]
	e.mu.RUnlock()
	if r == nil || r.proc == nil {
		return e.Reconcile()
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	r.proc.Restart(ctx)
	e.publishStatus()
	return nil
}

// DestinationInUse reports whether this engine is carrying id RIGHT NOW in a way
// a new start must not disturb: it is in the running set with a process that is
// starting, running or respawning, or its broadcast delay is still filling (#11)
// -- its process is published then, but not started until the delayed data is
// due -- or it is draining its tail or retiring. It is also true for an entry
// with no process at all. It is false for a destination that is absent, and for
// one whose process is held, failed or stopped: those are exactly the ones a
// fresh start is for.
func (e *Engine) DestinationInUse(id int64) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.draining[id] != nil || e.retiring[id] != nil {
		return true
	}
	d := e.dests[id]
	if d == nil {
		return false
	}
	if d.proc == nil || (d.delay != nil && !d.delay.due) {
		return true
	}
	switch d.proc.Status().State {
	case supervisor.StateRunning, supervisor.StateStarting, supervisor.StateReconnecting:
		return true
	}
	return false
}

// RestartDestination cycles one destination without touching anything else.
func (e *Engine) RestartDestination(id int64) error {
	e.mu.RLock()
	d := e.dests[id]
	// A delayed destination still filling its buffer has no FFmpeg BY DESIGN
	// (#11). Restarting one would start it now, on an idle private hub, for the
	// whole delay -- read as stalled, and with #20's quick-rejection clock
	// running against a socket that is not the attempt. The buffer is kept and
	// the start comes when the delayed data is due, as it would anyway.
	waiting := d != nil && d.delay != nil && !d.delay.due
	e.mu.RUnlock()
	if waiting {
		return nil
	}
	if d == nil || d.proc == nil {
		return e.Reconcile()
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	d.proc.Restart(ctx)
	e.publishStatus()
	return nil
}

func (e *Engine) onLog(l supervisor.LogLine) {
	e.bus.Publish(events.TypeLog, l)
}

func (e *Engine) onState(s supervisor.Status) {
	e.publishStatus()
}

// publishStatus asks for a status snapshot to go out. COALESCING: a burst of
// callers produces one immediate push and at most one more per window.
//
// Status() costs three database queries plus a routing.Compile for every
// destination that is not running, and onState fires it per process transition
// -- so a reconcile starting N destinations rebuilt the whole snapshot N times,
// each one describing state that the next was about to replace.
//
// Leading edge, deliberately. The first request publishes immediately, so a
// single event still reaches the UI with no added latency; only the ones piling
// up behind it are collapsed. A trailing-edge debounce would have made every
// isolated change feel slow, which is the trade this was NOT worth making.
//
// Falls back to publishing inline when the loop is not running -- before Start,
// and in the unit tests that drive an Engine directly -- so this is never a
// reason a status goes missing.
// publishStatus sends a status snapshot to the event bus.
//
// SYNCHRONOUS, and it stays that way. A coalescing version of this lived here
// briefly: Status() costs three database queries plus a routing.Compile per
// idle destination, and onState fires it per process transition, so a reconcile
// starting N destinations rebuilt the whole snapshot N times. Collapsing a burst
// into one immediate push plus at most one more per 150ms window is a real
// saving and it was measured as one.
//
// It also caused a REGRESSION, measured with scripts/../flake-rate on ten runs a
// side: with coalescing the failover suite handed a destination a backwards
// decode timestamp at a switch in 3 runs out of 10, and with this synchronous
// version it does so in 0. A platform drops the connection on a backwards DTS,
// so that is the failover tier failing at the one thing it exists to do.
//
// Whether the delay CREATED that or merely exposed a latent race in the switch
// path is not settled -- see issue #126, which stays open for it. What is
// settled is that this cost three in ten broadcasts to save some database reads
// on a path nobody had complained about, which is not a trade worth making.
func (e *Engine) publishStatus() {
	e.bus.Publish(events.TypeStatus, e.Status())
}

// statsLoop pushes host and bitrate stats on a fixed cadence, and refreshes
// the status snapshot so uptimes tick in the UI without polling.
func (e *Engine) statsLoop(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.bus.Publish(events.TypeStats, map[string]any{
				"system":  e.hostSystem(),
				"bitrate": e.mon.Bitrate(),
			})
			e.publishStatus()
		}
	}
}

func hashStrings(parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func clearDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// vaapiDevice is the render node a VAAPI rendition should use, from the
// detection generation the start already read (Tools.Probed at every start, so
// a hardware re-detect reaches a running engine).
// Anything other than a VAAPI encoder returns empty without asking.
//
// An empty result is the safe answer, not a failure: FFmpeg then uses its own
// default node, which is exactly the behaviour every install had before this
// existed. Being wrong in the restrictive direction here -- refusing to start a
// rendition because a device string could not be resolved -- would be worse
// than the software fallback it is meant to avoid.
func (e *Engine) vaapiDevice(r *db.Rendition, snap ffmpeg.Probed) string {
	if !isVAAPIEncoder(r.Encoder) {
		return ""
	}
	dev := snap.GPU.VAAPIDevice
	if dev == "" {
		e.log.Info("no VAAPI render node chosen; FFmpeg will use its default")
	} else {
		e.log.Info("VAAPI render node selected", "device", dev)
	}
	return dev
}

func isVAAPIEncoder(e db.VideoEncoder) bool { return strings.HasSuffix(string(e), "_vaapi") }

// reconcileCount is how many times Reconcile has been entered. Test-only; see
// the field's comment for why it is a field.
func (e *Engine) reconcileCount() int64 { return e.reconciles.Load() }
