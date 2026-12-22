// Package api is the HTTP surface: a JSON REST API, a WebSocket for live
// telemetry, and the embedded single-page UI, all on one listener.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/rainmanjam/polyemesis/internal/activityhub"
	"github.com/rainmanjam/polyemesis/internal/alerts"
	"github.com/rainmanjam/polyemesis/internal/analytics"
	"github.com/rainmanjam/polyemesis/internal/auth"
	"github.com/rainmanjam/polyemesis/internal/automod"
	"github.com/rainmanjam/polyemesis/internal/chat"
	"github.com/rainmanjam/polyemesis/internal/clips"
	"github.com/rainmanjam/polyemesis/internal/config"
	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/diag"
	"github.com/rainmanjam/polyemesis/internal/engine"
	"github.com/rainmanjam/polyemesis/internal/events"
	"github.com/rainmanjam/polyemesis/internal/eventstream"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/hooks"
	"github.com/rainmanjam/polyemesis/internal/jobs"
	"github.com/rainmanjam/polyemesis/internal/oauth"
	"github.com/rainmanjam/polyemesis/internal/obsbridge"
	"github.com/rainmanjam/polyemesis/internal/offload"
	"github.com/rainmanjam/polyemesis/internal/overlay"
	"github.com/rainmanjam/polyemesis/internal/polls"
	"github.com/rainmanjam/polyemesis/internal/publish"
	"github.com/rainmanjam/polyemesis/internal/recording"
	"github.com/rainmanjam/polyemesis/internal/relay"
	"github.com/rainmanjam/polyemesis/internal/routing"
	"github.com/rainmanjam/polyemesis/internal/secrets"
	"github.com/rainmanjam/polyemesis/internal/startupenv"
	"github.com/rainmanjam/polyemesis/internal/stats"
	"github.com/rainmanjam/polyemesis/internal/tlsx"
	"github.com/rainmanjam/polyemesis/internal/transcribe"
	"github.com/rainmanjam/polyemesis/internal/upgrade"
	"github.com/rainmanjam/polyemesis/internal/web"
)

// routeDestinationExpert is the expert-override route registered for GET, PUT and DELETE.
const routeDestinationExpert = "/destinations/{id}/expert"

// errInvalidID is the 400 body every {id} route returns for an unparseable path id.
const errInvalidID = "invalid id"

// eng is the engine an unscoped request operates on: the default source's.
//
// Every endpoint that predates sources goes through here, which is what keeps
// the whole existing API and UI working while multi-source runs underneath.
//
// IT CAN BE NIL, and that is a normal state rather than a bug. What used to
// stand here said the opposite -- "it cannot be nil in a running server",
// leaning on the last-source delete guard and on Manager.Start refusing an
// install with no engines -- and both halves were already false: Manager.Sync
// logs and continues when engine.New fails, so an install where every source
// failed to build serves every one of these handlers with nil. A fresh install
// with no source yet is the same state, reached deliberately.
//
// Nil means "this install has no programme", and the answer to a request that
// needs one is a refusal, not a panic and not a pretend engine. Where that
// refusal is imposed is requireSource, at the router: see its comment for what
// the guard does and does not promise. Readers that can answer honestly for an
// absent programme go through engOrNil instead.
func (s *Server) eng() *engine.Engine { return s.mgr.Default() }

// clock is the server's time. See the now field.
func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// engOrNil is eng() for the callers that have to answer for an absent engine,
// and it exists to make that answer ATOMIC.
//
// Two properties, and the second is the one that was got wrong:
//
//	It tolerates a Server with no manager at all -- every server in this
//	package's unit tests -- where eng() would panic inside Manager.Default
//	before there is an engine to test.
//
//	It reads the engine set ONCE. eng() re-derives from Manager.Engines under
//	m.mu on every call, and Manager.reconcile deletes from that map when a
//	source is deleted, as does Manager.Stop when the process drains. A caller
//	that wrote `if s.eng() == nil { ... }; s.eng().Hub()` therefore tested one
//	engine and dereferenced another, and the guard bought nothing at exactly
//	the moment it was needed: the last source going away under a scrape.
//
// Capture the return value and use THAT. See audit.go's eng := s.eng(), which
// is the shape the rest of this package already uses.
func (s *Server) engOrNil() *engine.Engine {
	if s.mgr == nil {
		return nil
	}
	return s.eng()
}

// reconcile makes what is running match what is stored, for EVERY programme.
//
// Through the manager, never through one engine, and that is the fix rather
// than a tidy-up. Eleven handlers called s.eng().Reconcile(), which reconciles
// the DEFAULT source and nothing else -- so on an install with two programmes,
// editing the second one's destination saved the row and reconciled the first.
// Nothing on screen said so: the response was a 200 and the change simply did
// not take until a restart. sources.go's opening comment has described this
// hazard for the source routes since they landed; it was never true only of
// them.
//
// Manager.Reconcile is a superset of the old call in the direction that
// matters: it re-derives the engine set from the sources table and then
// reconciles each engine, so the default programme is still reconciled and the
// others stop being skipped. It costs a Sync per mutation, which is a store
// read and a map comparison.
//
// A nil manager is not an error. Every server in this package's unit tests has
// one, and the caller's question -- "is what is running what is stored" -- is
// answered by "nothing is running" rather than by a failure.
//
// ONE CALLER, AND IT IS reconcileNow. #709 collapsed sixteen call sites onto
// that helper because two spellings of the failure handling lived here side by
// side; TestReconcileHasOneSpellingAndItsResultCannotBeDropped is what keeps
// this from growing a second one.
func (s *Server) reconcile() error {
	if s.reconciled != nil {
		s.reconciled()
	}
	if s.mgr == nil {
		return nil
	}
	return s.mgr.Reconcile()
}

// reconcileNow is the ONLY spelling of "apply this mutation to the pipeline".
// It returns the sentence to hand the operator, empty when the reconcile
// succeeded. #709.
//
// THE MISTAKE IT REMOVES. Sixteen handlers called s.reconcile() and two
// spellings lived in the same package: three turned the error into a 500, and
// twelve logged it at Warn and returned success. Nothing in the signature said
// which was right, so a new handler written by copying its nearest neighbour
// got whichever one that neighbour happened to be.
//
// WHY THE SILENT SPELLING IS WORSE THAN IT LOOKS. Engine.Reconcile returns
// early on a reconcileOutputs error, so preview, clips, captions and loudness
// are skipped with it; Manager.Reconcile returns firstErr. And reconcile is
// EVENT-DRIVEN WITH NO TICKER -- engine.go says so in as many words -- so a
// failure is never retried. Stored state and the running FFmpeg diverge until
// the next successful mutation or a restart, while the response said 200 and
// the UI raised a green toast.
//
// The worst case is invisible: a destination delete returned {"status":
// "deleted"}, the row left the list, and the FFmpeg child kept publishing to a
// destination the console no longer draws.
//
// WARNING RATHER THAN CONTROL, deliberately. Refusing the write would be wrong:
// the row genuinely was saved, and a 500 invites a retry that re-POSTs a
// destination. The honest ceiling is that the response states what did not
// happen.
//
// AT ERROR, NOT WARN. Nothing retries this, so it is not a transient to be
// noted -- it is a divergence that persists until somebody acts.
func (s *Server) reconcileNow(action string) string {
	err := s.reconcile()
	if err == nil {
		return ""
	}
	s.log.Error("the pipeline was not reconciled after a change was saved; "+
		"stored state and the running processes have diverged and nothing retries this",
		"action", action, "err", err)
	return action + " was saved, but the running pipeline could not be updated to " +
		"match it: " + err.Error() + ". Nothing retries this automatically; the change " +
		"takes effect on the next successful save or a restart."
}

// writeMutation writes a mutation's response with the reconcile warning folded
// in, under the key the SPA already reads for a partial success. #709.
//
// THROUGH THE MARSHALLED FORM rather than a field on every response type,
// because the payloads here are a mix of maps and a dozen typed structs and
// adding a field to each is exactly the per-site decision this is removing.
// The shape is preserved exactly; one key is added, and only when there is
// something to say.
//
// A payload that is not a JSON object -- an array, a bare string -- cannot
// carry the key, so it is written unchanged and the warning is logged. No
// mutation response in this package has that shape today, and
// TestReconcileHasOneSpellingAndItsResultCannotBeDropped keeps every reconcile
// result going through this helper.
func writeMutation(w http.ResponseWriter, status int, warning string, v any) {
	if warning == "" {
		writeJSON(w, status, v)
		return
	}
	raw, err := json.Marshal(v)
	if err != nil {
		writeJSON(w, status, v)
		return
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		writeJSON(w, status, v)
		return
	}
	msg, err := json.Marshal([]string{warning})
	if err != nil {
		writeJSON(w, status, v)
		return
	}
	// APPENDED TO warnings RATHER THAN A KEY OF ITS OWN, because two handlers
	// already build that array and the SPA already renders it. A second array
	// meaning the same thing is a second thing for the next reader to miss.
	if existing, ok := obj["warnings"]; ok {
		var list []string
		if err := json.Unmarshal(existing, &list); err == nil {
			list = append(list, warning)
			if merged, err := json.Marshal(list); err == nil {
				msg = merged
			}
		}
	}
	obj["warnings"] = msg
	obj["reconcileFailed"] = json.RawMessage("true")
	writeJSON(w, status, obj)
}

// writeMutationNoContent is writeMutation for a handler whose success is 204.
//
// A 204 has no body to put a warning in, so a reconcile that failed must change
// the STATUS: 200 with the warning, rather than a silent 204 that says the
// whole operation succeeded.
func writeMutationNoContent(w http.ResponseWriter, warning string) {
	if warning == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"warnings":        []string{warning},
		"reconcileFailed": true,
	})
}

// writeMutationNoContentOrWarnings is writeMutationNoContent for a handler
// that may also have something of its own to say: 204 when there is nothing,
// otherwise 200 with its warnings, the reconcile's appended after them by
// writeMutation exactly as for any other mutation.
func writeMutationNoContentOrWarnings(w http.ResponseWriter, warning string, warnings []string) {
	if len(warnings) == 0 {
		writeMutationNoContent(w, warning)
		return
	}
	writeMutation(w, http.StatusOK, warning, map[string]any{"warnings": warnings})
}

// tools is the FFmpeg this install detected.
//
// OFF THE MANAGER, NOT OFF AN ENGINE, and that is the whole point of it having
// a name of its own. Every engine is handed the same *ffmpeg.Tools -- it
// describes the box, not a programme -- so reading it through s.eng() made
// /system, /encoders, /fonts, the clip planner and the upload probe depend on
// a pipeline being up to answer a question about the machine.
//
// Nil when this build has no manager, which is every server in this package's
// unit tests, and nil is a value each caller has to handle: only Tools'
// METHODS are nil-receiver safe, its FIELDS are not. See ffmpeg.Tools.HasFilter
// versus ffmpeg.Tools.FFmpeg.
func (s *Server) tools() *ffmpeg.Tools {
	if s.mgr == nil {
		return nil
	}
	return s.mgr.Tools()
}

// hostSystem is this box's CPU and memory, from the one sampler the manager
// runs. Not from an engine: see engine.Manager.Host.
//
// A build with no manager reports the zero snapshot rather than panicking.
// That is not a claim that the box is idle -- it is the same "nothing has
// looked yet" the sampler itself answers with before its first tick.
func (s *Server) hostSystem() stats.System {
	if s.mgr == nil {
		return stats.System{}
	}
	return s.mgr.Host().System()
}

// ingestBitrate is the arrival series the dashboard graphs, empty when no
// programme is running.
//
// The check is HERE, in the handler layer, and not a nil-receiver guard on
// stats.Monitor. That is the deliberate half of it. stats.Monitor and
// relay.Hub describe a pipeline that is up; teaching them to answer for one
// that is not spreads "there is nothing running" into two packages that have
// no way to say so, and the next reader of Monitor.Bitrate would have to
// wonder which of its zeroes meant idle and which meant absent. The API is
// where the question "is there a programme at all" is already asked, so it is
// where it is answered.
//
// Empty rather than a single zero sample: the graph draws no line for a series
// it has never had a reading of, which is the truth, where a zero reading
// claims a measured silence.
//
// ONE engOrNil, and the result is what gets dereferenced. See engOrNil.
func (s *Server) ingestBitrate() []stats.Sample {
	e := s.engOrNil()
	if e == nil {
		return []stats.Sample{}
	}
	return e.Monitor().Bitrate()
}

// relayStats is the fan-out hub's throughput, zero when no programme is
// running. Same reasoning as ingestBitrate, and the zero value is honest: no
// hub exists, so nothing has been received, replicated or dropped.
func (s *Server) relayStats() relay.Stats {
	e := s.engOrNil()
	if e == nil {
		return relay.Stats{}
	}
	return e.Hub().Stats()
}

// clipDir is where captured clips live: recordings/clips, one directory for
// the whole install.
//
// Off the CONFIG, not off an engine, for the same reason Server.recordings is:
// engine.New computes this exact path from the same cfg.RecordingsDir(), so
// every engine names the same directory and a clip an operator captured
// yesterday is still on disk after the programme that made it was deleted.
//
// It is a real base directory and must stay one. clips.Resolve confines a
// downloaded name against it, and a nil-safe accessor answering "" would turn
// that confinement into confinement against nothing. See jobs.go's ruling on
// the same question for recordings.
func (s *Server) clipDir() string {
	return filepath.Join(s.cfg.RecordingsDir(), clips.Subdir)
}

// recordings is the shared, read-only view of the recordings directory:
// usage, deletes, and the path confinement the downloads run through.
//
// Off the manager for the same reason tools is, plus one of its own:
// recordings deliberately outlive the source that made them
// (recordings.source_id is ON DELETE SET NULL), so an operator clearing disk
// after deleting a programme is exactly the caller this must still serve.
//
// The pure PATH readers do not come through here at all -- they take
// s.cfg.RecordingsDir() directly, because a directory name needs no manager.
//
// It requires a manager and does not pretend otherwise: a nil one panics here
// exactly as s.eng() did, rather than handing back a Manager whose Dir() is ""
// and turning every confinement below it into confinement against nothing.
func (s *Server) recordings() *recording.Manager { return s.mgr.Recordings() }

// storageVerdict is the free-space guard's answer: whether the floor has
// stopped recording, and the sentence that says why.
//
// OFF AN ENGINE, and it is the one reader in this group that stays there. The
// floor itself describes the volume, but the HALT does not -- it is one
// recorder child being stopped, by the guard on THAT engine's own recording
// manager (recording.WithStorageGuard in engine.New). The shared read-only
// manager drives no recorder, so nothing ever calls CheckFreeSpace on it and
// its StorageState is the zero value for the life of the process. Serving that
// would tell the operator everything is fine on the one page whose job is to
// explain a recorder that stopped on its own -- see the field comment on
// recording.DiskUsage.Storage.
//
// ANY ENGINE THAT HAS HALTED, not the default one (#579). The floor is
// install-wide -- one volume, one free-space limit, one Recording block, see
// engine.effectiveSettings -- but the HALT is not: it is one recorder child
// being stopped by the guard on THAT engine's own recording manager. On a
// two-programme install where programme 2 is recording and programme 1 is not,
// asking the default engine reported the zero verdict while programme 2's
// recorder had already been stopped: recording had halted and the one endpoint
// whose job is to explain a recorder that stopped on its own said nothing had.
//
// The FIRST halt in display order wins rather than a merge, because the
// question the banner asks is "has the floor stopped recording", which is
// answered by one programme having stopped, and Reason is a sentence for a
// human rather than a set to union.
//
// No engine, or no engine halted, means the zero verdict, and that is the TRUE
// answer rather than a fallback: nothing has been halted.
func (s *Server) storageVerdict() recording.StorageState {
	if s.mgr == nil {
		return recording.StorageState{}
	}
	for _, e := range s.mgr.Engines() {
		if st := e.Recordings().Storage(); st.Halted {
			return st
		}
	}
	return recording.StorageState{}
}

// Server wires the HTTP layer to everything else.
type Server struct {
	// freshKey serialises Facebook key renewals per destination, and destInUse
	// is a test seam for Manager.DestinationInUse. See facebook_fresh_key.go.
	freshKey  freshKeyGuard
	destInUse func(id int64) bool
	// keyTestState is the Twitch stream-key test. See destinations_keytest.go.
	keyTestState
	// uploadFreeBytes is Options.UploadFreeBytes; nil means the real volume.
	uploadFreeBytes func(path string) (uint64, error)
	// liveLevels and probeRunner are test seams; nil means the real thing. See
	// liveLevelsAvailable and runProbe.
	liveLevels  func() bool
	probeRunner func(ctx context.Context, name string, args []string) ([]byte, error)
	// ingestStops runs stop-on-ingest-loss stops that are off the OBS worker;
	// see autostop.go.
	ingestStops ingestStopRunner
	// sceneSource replaces the live ingest layout a scene rule's preset is built
	// against (a test seam; nil means the programme's engine).
	sceneSource func(*int64) routing.Source

	log *slog.Logger
	// acctHealth is each connected account's last token-refresh outcome (A5).
	// The zero value is ready; see account_health.go.
	acctHealth accountHealthBook
	// verticalPairs holds the YouTube pairings under way, so two requests cannot both create a vertical stream.
	// The zero value is ready; see youtube_vertical.go.
	verticalPairs verticalPairsInFlight
	// verticalHealth paces the vertical status read to one YouTube call a minute per pair (#7).
	// The zero value is ready; see youtube_vertical.go.
	verticalHealth verticalHealthPacer
	// now is the one clock the server's time-dependent features read (the vertical status pacer, the
	// audience sampler, the YouTube quota day). Nil in production: the wall clock. A test sets it to
	// fix the time of day instead of racing Pacific midnight or sleeping a minute; see clock.
	now func() time.Time
	// verticalHalfLive and verticalChargeQuota are seams for tests. Nil in production: the engine
	// answers liveness and the shared YouTube allowance is charged.
	verticalHalfLive    func(ids ...int64) bool
	verticalChargeQuota func(cost int) bool
	// audience is the cross-platform analytics sampler (Wave 4 #4), nil without a store.
	// analyticsRunning is its test seam; nil in production. See analytics.go.
	audience         *analytics.Sampler
	analyticsRunning func() map[int64]bool
	// ytQuotaShared is the install's one YouTube allowance, bound to the
	// configured Google client and drawn on by chat, the vertical read, the
	// sampler and the oauth request meter.
	// ytVideos is each YouTube account's live video, remembered by the
	// sampler so a tick is one videos.list. See analytics.go.
	ytQuotaShared *chat.YouTubeQuota
	// exportNamesMu makes picking a short's free file name and queueing its
	// job one step (submitClipExport), so concurrent exports of one span get
	// a file each.
	exportNamesMu sync.Mutex
	ytVideosMu    sync.Mutex
	// ytStudio caches each YouTube account's upcoming events for the calendar; see youtube_studio_events.go.
	ytStudioMu sync.Mutex
	// ytStudioFlight is one lock per account, so simultaneous requests for one account share a refresh (single flight)
	// while other accounts, and every cache hit, never wait behind it.
	ytStudioFlight map[int64]*sync.Mutex
	ytStudio       map[int64]studioCacheEntry
	ytVideos       map[int64]ytLiveVideo
	// reconciled, when set, is told each time reconcile runs. A test seam: the engine's own status
	// reads stored rows too, so it cannot tell a reconciled create from an unreconciled one.
	reconciled func()
	// diag is the debug-mode recorder and diagLevel the runtime log level it
	// moves with. Both nil on a build without debug mode, which the handlers
	// report as recording:false rather than as a missing route.
	diag      *diag.Recorder
	diagLevel *diag.Switch
	cfg       config.Config
	store     *db.DB
	box       *secrets.Box
	mgr       *engine.Manager
	// deliveringFn answers whether a destination is delivering. Nil means the live process table; tests set it.
	deliveringFn func(destinationID int64) bool
	bus          *events.Broker
	sessions     *auth.Manager
	logins       *auth.Throttle
	// setups throttles POST /api/v1/setup per client address.
	//
	// SEPARATE FROM logins, not shared with it. They count different things
	// about the same address and merging them would let either one lock the
	// operator out of the other: a first-boot race would spend the login
	// allowance the admin needs the moment setup succeeds, and a mistyped
	// password would slow down the one request that creates the account.
	setups *auth.Throttle
	// xhooks limits failed signatures on the X webhook per client address (see xFailLimiter).
	xhooks *xFailLimiter

	// beacons is the public player's QoE endpoint state, and nextStart caches
	// the offline card's countdown. See playout_player.go.
	beacons   beaconGate
	nextStart nextStartCache

	// setupCode is the one-time code POST /setup requires on a fresh install.
	// Nil once an admin exists, and nil in a server built without one, which
	// refuses setup rather than accepting it. See auth.SetupCode.
	setupCode *auth.SetupCode

	// proxies is who may speak for a client's address through
	// X-Forwarded-For. Nil when trustProxyHeaders is off. Every place that
	// needs a client address goes through auth.ClientIP with this, so the
	// throttles and the audit log cannot disagree about who is trusted.
	proxies *auth.Proxies
	// providers is the OAuth provider set every handler resolves through, and
	// it replaced five function-pointer fields on this struct.
	//
	// Those fields -- ingestForFn, pushMetadataFn, pushComplianceFn,
	// pushBroadcastFn and rescheduleFn -- all existed for one reason, which
	// each of their comments stated: internal/oauth resolved a provider through
	// package-level functions against production hosts, so no test in THIS
	// package could aim a provider anywhere it controlled, and the last
	// observable point before a request left the process was a closure wrapped
	// around the call. Four of the five received the pusher as a parameter,
	// which made that closure a stand-in for an interface value the test could
	// have supplied outright if it had been able to build one.
	//
	// oauth.Set is that missing injection point. The zero value resolves to the
	// platforms' real hosts, so a server built with no Providers -- which is
	// every server in production -- behaves exactly as it did; a test hands in
	// oauth.NewSet(oauth.WithBaseURL(srv.URL)) and every call this package makes
	// lands on its own httptest server instead.
	//
	// Resolve EVERY capability through this field, never through the
	// package-level oauth.Get/As[MetadataPusher]/As[CompliancePusher]/As[TargetedProvider]. A handler
	// that mixes the two holds a stubbed provider and a production one at the
	// same time, which is the partially-redirected provider internal/oauth's
	// endpoints.go opens by warning about.
	providers oauth.Set
	// tls is the same Provider the listener is serving from, so the status
	// card describes the certificate actually in use rather than re-deriving
	// one — a second Provider in selfsigned mode would rewrite the material
	// on disk out from under the running listener. Nil is tolerated: the
	// status endpoint then reports the configured intent only.
	tls     *tlsx.Provider
	version string
	// startedAt is the process start, which is what the uptime metric reports.
	startedAt time.Time

	// httpHelper is whether the plain-HTTP companion on :80 got the port, set
	// by cmd/polyemesis after it tries. Nil means nothing tried in this
	// process, which is a different answer from "tried and failed" and the
	// ACME preflight reports it as such. See SetHTTPHelperStatus.
	httpHelper atomic.Pointer[httpHelperStatus]

	// resolveHost and localAddrs are the ACME preflight's two windows onto the
	// machine — where a name points, and which addresses this host holds. Nil
	// means ask the real resolver and the real interfaces, which is what a
	// running server wants; a test supplies its own so the checks can be driven
	// without a network. See acme_preflight.go.
	resolveHost func(context.Context, string) ([]net.IP, error)
	localAddrs  func() ([]net.Addr, error)

	// upgradeMethod and execPath are how this install was put on the box and
	// what an upgrade would replace. Both are settled ONCE, in New, because
	// both are properties of the process rather than of a request: Detect reads
	// the environment and /proc/self/cgroup, os.Executable reads the same
	// argv-derived path every time, and neither answer can change without this
	// process ending. Deciding them per request would put file stats in a
	// handler and buy nothing.
	//
	// PLAIN FIELDS, not an interface or an Options entry, so a test can build
	// &Server{upgradeMethod: ..., execPath: ...} the way version_check_test.go
	// already builds a server for the version endpoints. Their zero values are
	// safe: an empty Method makes upgrade.PlanFor report "unrecognised install
	// method", which is a refusal, and a refusal is the correct answer from a
	// server that never established how it was installed.
	upgradeMethod upgrade.Method
	execPath      string

	// uiFS overrides the embedded UI filesystem the NotFound terminal serves.
	// Nil -- which is every server this binary builds -- means web.Handler(),
	// the embedded bundle, unchanged. See uiHandler for why the seam exists.
	uiFS fs.FS

	// The post-production tier. Every one of these is optional and every
	// handler that reads one checks first, because a build that has not wired
	// the queue yet must still serve the console — the library's search and
	// session views work perfectly well without a job ever running.
	jobq    *jobs.Queue
	gov     *jobs.Governor
	whisper *transcribe.Tools

	// env is the startup environment, read once by main. publishGates is its
	// clip-publishing slice; publishConfirm belongs to clip publishing too.
	env            startupenv.Env
	publishGates   publish.Gates
	publishConfirm *confirmBook

	// chat is the unified cross-platform chat fan-in. Optional like everything
	// above it: a build with no chat wired serves the pane read-only from the
	// stored scrollback rather than hiding it.
	chat *chat.Hub
	// chatWire serialises every change to WHICH accounts have a chat attached:
	// StartChat, a connect (attachAccountChat) and the two detaches. Each one
	// re-reads the database under it, so whichever runs last sees the last
	// write, and the Hub agrees with platform_accounts whatever order a connect
	// and a disconnect land in. See chat_wiring.go.
	chatWire sync.Mutex
	// chatLife is the server-lifetime context StartChat was given. A connect
	// attaches under it rather than under its request, whose context ends with
	// the redirect and would take the new chat with it. Nil until StartChat
	// runs; guarded by chatWire.
	chatLife context.Context // NOSONAR godre:S8242: the ctx cmd/polyemesis passes StartChat, cancelled at process shutdown; a connect attaches its chat under it, so the chat outlives the OAuth redirect's request
	// twitchChatDial replaces the Twitch IRC dial. A test seam: nil in
	// production, where the adapter dials irc.chat.twitch.tv itself.
	twitchChatDial func(context.Context) (net.Conn, error)
	// beforeChatAttach and whileChatAttach are test seams on a connect's attach:
	// the first runs after the account is stored and before chatWire is taken,
	// the second under chatWire once the row has been re-read. They are how the
	// tests land a disconnect at exactly those two points. Nil in production.
	beforeChatAttach func()
	whileChatAttach  func()
	// automodBudget is the install's hourly model spend, owned here rather
	// than by the connector because ApplyAutomod rebuilds the connector on
	// every settings save. See internal/automod/budget.go.
	automodBudget *automod.Budget
	// automodSecondaryBudget is the secondary model checker's, kept apart so
	// a primary outage that sends every message to the secondary cannot spend
	// the primary's allowance -- each checker's ceiling is the one the operator
	// set for it.
	automodSecondaryBudget *automod.Budget
	// automodState is what must outlive a settings save: strike counts, the
	// raid window and the learned moderator names. ApplyAutomod rebuilds the
	// engine on every save; a save in the middle of a raid must not wipe them.
	automodState *automod.Persistent
	// packMu serialises the Twitch pack term sync and its reversal: two at once
	// would both list, both add, and race to record.
	packMu sync.Mutex
	// automodTestPrimary / automodTestSecondary allow one Test run per
	// checker at a time. A Test is three paid calls, and an impatient
	// double-click should not be six.
	automodTestPrimary, automodTestSecondary sync.Mutex

	// hooks is the shared lifecycle-webhook dispatcher. Optional like
	// everything else in this block: a build with none wired still serves the
	// hooks page, listing stored hooks and reporting that nothing is delivering
	// -- which is the difference an operator needs to see.
	hooks *hooks.Dispatcher
	// offload is nil when the service is not wired (most tests).
	offload *offload.Service

	// stream is the real-time events hub behind GET /events. Optional: nil
	// answers 503 there, and every publish through it is nil-safe.
	stream *eventstream.Hub

	// policy is what registerRoutes recorded about each route; see route_policy.go.
	policy atomic.Pointer[routePolicy]

	// overlayGate is the chat overlay's display gate, read for its counters
	// only. Optional. overlayKicks ends open overlay streams when a key is
	// rotated or revoked (overlays.go).
	overlayGate  *overlay.Gate
	overlayKicks overlayKicker
	// obs is the OBS bridge (#16). Optional: nil answers its routes with what
	// is stored and refuses the script's POST with a 503.
	obs *obsbridge.Bridge
	// obsDocMu serialises the read-modify-write of the stored OBS bridge
	// document: the PUT, and the prune a destination or programme delete runs
	// (pruneOBSReferences). Without it a delete landing inside a save could
	// put back an id the prune had just removed, or drop the save.
	obsDocMu sync.Mutex
	// polls is the chat poll counter (#14), or nil without chat. polls.go.
	polls *polls.Engine
	// activity is the viewer-activity hub (internal/activityhub), or nil; the
	// activity routes answer 503 without it. activityGate is the alerts
	// overlay's gate, read for its counters only. activityTests limits "Send
	// test alert". activity.go.
	activity      *activityhub.Hub
	activityGate  *overlay.ActivityGate
	activityTests activityTestLimiter
	// mirroredPolls lists the native Twitch polls polyemesis created when it
	// mirrored a chat poll, so the EventSub source does not report them a
	// second time (D9). Its zero value is ready. polls.go, activity_wiring.go.
	mirroredPolls activityhub.MirrorLedger
	// twitchEventSub aims the EventSub source at a stub. A test seam: the zero
	// value is Twitch itself.
	twitchEventSub twitchEventSubSeam

	// lifecycle drives platform broadcast state -- when a broadcast goes live,
	// and when it ends. Nil when the server was built without a store, which is
	// how several tests in this package build one.
	//
	// It is reached from outside this package only as an engine.LifecycleObserver
	// (see Lifecycle) and as two loop entry points. Everything it is allowed to
	// do is fixed at construction in New: a store handle whose only lifecycle
	// method writes one column, a provider set, a token refresher and an
	// escalation callback. See the header of lifecycle.go.
	lifecycle *lifecycleCoordinator
	// rollover is the planned-rollover sweep (#19). Built beside the lifecycle coordinator, with the same narrow
	// host: a token source, a predicate and one restart. See rollover.go.
	rollover *rolloverCoordinator

	// kickKeys caches Kick's webhook signing key. One per server rather than
	// one per adapter: the key belongs to Kick, not to an account, so two
	// connected Kick channels share the fetch.
	kickKeys *chat.KickKeyFetcher

	// devices holds the device-code authorizations this process has started but
	// not finished. A VALUE, not a pointer, because its zero value is usable and
	// several tests in this package build &Server{} by hand; see device_flow.go
	// for why the state is in memory rather than in a table.
	devices deviceFlows

	// revokedMu guards wsPingEvery.
	//
	// It used to guard a `revoked` set as well -- the process-local half of API
	// token revocation. That set is gone: the /ws tick asks the store directly
	// (Server.tokenRevoked, #706), so there is no second half to keep in sync
	// and no deletion path that can forget to write it.
	revokedMu sync.RWMutex
	// wsPingEvery overrides pingPeriod, and is set only by tests.
	//
	// The revocation check rides the existing ping tick, so a test of it has to
	// wait a tick, and the real tick is 25 seconds. The alternative was to
	// export the check and call it directly, which would test the map and not
	// the thing that was broken -- that a socket already open stops receiving.
	wsPingEvery time.Duration

	// settingsMu is the one serialisation boundary between a playlist
	// reference existing and an upload it names being removable.
	// handlePutSettings holds it across validating and storing a settings
	// document; handleDeleteMedia holds it across checking whether a stored
	// playlist item names the upload being deleted and removing that
	// upload's files. Without a shared lock the two can interleave: a save
	// that already passed its own existence check can still commit after a
	// concurrent delete decided the same upload was unreferenced, leaving a
	// freshly saved item pointing at a file that is gone -- exactly the
	// state the delete's in-use guard exists to prevent. Neither handler is
	// hot enough for the coarse scope to matter.
	settingsMu sync.Mutex
	// trackGainMu serialises POST /destinations/{id}/tracks/{track}/gain, and
	// PUT /destinations/{id} against it. Each is a read-modify-write of a whole
	// row followed by a reconcile whose outcome it reads back; two keys pressed
	// together, or a key pressed while the editor saves, must not overwrite each
	// other's change or read each other's outcome.
	trackGainMu sync.Mutex

	// preannounceMu guards announceFails, which the pre-announce sweep mutates
	// and nothing else reads.
	preannounceMu sync.Mutex
	// announceFails counts CONSECUTIVE failures per SHOW -- creates as well as
	// reschedules, which is why it is no longer named for one of them.
	//
	// Keyed per (destination, schedule) rather than per destination, because a
	// destination now holds one broadcast per schedule: a per-destination count
	// would let one schedule's create fail three times and trip the give-up on
	// ANOTHER schedule's perfectly good broadcast, orphaning its event page.
	//
	// A named struct key rather than the two ids packed into an int64. The
	// packing was safe for any id below 2^31 and it was still the wrong shape:
	// a key that has to be encoded and decoded is one a reader has to verify,
	// and Go compares struct keys natively.
	//
	// In memory on purpose: a restart resetting the count only means the sweep
	// is more patient, which is the safe direction.
	announceFails map[showKey]int
	// templateCreateHolds is when a recurring template's next platform create for a destination may be tried,
	// after a refusal (recurring.go, templateCreateBackoff). Guarded by preannounceMu.
	templateCreateHolds map[showKey]time.Time

	// auditSink diverts audit events instead of publishing them, and is set
	// only by tests.
	//
	// It exists because the alternative is untestable rather than merely
	// awkward. publishAudit needs a manager and a started engine, and this
	// package's tests have neither, so without a seam every audit publish is a
	// no-op under test and the wiring in the handlers -- which endpoint raises
	// what, on which branch -- cannot be asserted at all. Removing all five
	// call sites left the package green.
	auditSink func(alerts.Event)
	// delayDumper stands in for the manager on the dump routes, and is set
	// only by tests, for auditSink's reason: this package has no engine, and
	// without it a dump handler cannot be driven past its first refusal.
	delayDumper delayDumper
	// farewellSink diverts the delivery a deleted alert rule is sent, AFTER
	// the enabled and subscription checks, for the reason auditSink exists:
	// without it the only way to see that a rule was NOT sent its farewell is
	// to stand up an endpoint and wait for a goroutine that never comes.
	farewellSink func(alerts.Rule, alerts.Event)

	// probeBin supplies the ffprobe path directly, and is set only by tests.
	//
	// Same shape as auditSink. Its original justification was that probeUpload
	// reached ffprobe through s.eng().Tools() and this package's tests have no
	// manager, so probing was skipped and deleting the probe call left the
	// package green -- review found that; the tests did not. probeUpload now
	// reads the detection off the MANAGER (Server.tools), so a fixture that
	// builds one no longer needs a seam at all, and
	// media_probe_wiring_test.go's pair is exactly that fixture.
	//
	// What it still buys is the cheap fixture: the twenty-odd cases in
	// media_probe_test.go and upload_verdict_test.go aim a fake prober at one
	// upload each, and they run on testServer -- no manager, no ports, no
	// engines. Rebuilding each of those around a started manager would trade a
	// one-line override for a second of setup per case, and it is the same
	// binary either way.
	probeBin string

	// encodeBin supplies the ffmpeg path for probeUpload's duration count, and
	// is set only by tests.
	//
	// The sibling of probeBin and it stands or falls with it. The branch it
	// reaches is the one that COUNTS the length of a raw elementary stream
	// (#218), which no other test exercises: a test that sets probeBin and
	// leaves this empty exercises the refusal; one that sets both exercises the
	// count.
	encodeBin string

	// probeTimeout overrides probeUploadTimeout, and is set only by tests.
	//
	// Zero means the constant. It exists because probeUploadTimeout is 30
	// seconds and the behaviour that needs asserting -- a probe that runs out
	// of time is treated as "could not check" and the upload is kept -- would
	// otherwise cost half a minute per run, which is how a check ends up
	// deleted rather than fixed.
	probeTimeout time.Duration
}

// showKey identifies one scheduled show: a destination, and the schedule that
// puts a broadcast on it.
type showKey struct {
	DestinationID int64
	ScheduleID    int64
}

// Options configures the server.
type Options struct {
	Log     *slog.Logger
	Config  config.Config
	DB      *db.DB
	Secrets *secrets.Box
	Engine  *engine.Manager
	Events  *events.Broker
	Version string
	// Diag is the debug-mode recorder, and DiagLevel the runtime log level it
	// moves with. Both optional: a build without them answers the debug routes
	// with recording:false rather than 404ing, because "we cannot offer this"
	// and "the route is gone" are different problems.
	Diag      *diag.Recorder
	DiagLevel *diag.Switch
	// TLS is the provider the HTTP listener was built from. Optional; without
	// it the TLS status endpoint can only report what config.yaml asked for.
	TLS *tlsx.Provider

	// Jobs is the background work queue. Optional: without it the jobs page
	// reports that no queue is running and the library hides its submit
	// buttons rather than offering work nothing will pick up.
	Jobs *jobs.Queue
	// Governor is the resource policy. Optional even when Jobs is set, and the
	// absence is reported as "not governed" rather than as "allowed": an
	// operator who cannot see a gate must not be told there is one.
	Governor *jobs.Governor
	// Whisper is the startup detection of whisper.cpp. A nil pointer is a
	// perfectly ordinary machine without it installed; every method on Tools
	// is nil-receiver safe for exactly this reason.
	Whisper *transcribe.Tools

	// Env is the process environment switches, read once at startup (see
	// startupenv). The zero value leaves every switch off and every key empty.
	Env startupenv.Env
	// Chat is the chat Hub. Optional: without it the chat page reports that no
	// platform is connected and still shows the stored history.
	Chat *chat.Hub
	// AutomodBudget is the install's hourly model spend counter. Created once
	// where the process starts and handed to every model built afterwards, so
	// a settings save rebuilds the connector without refilling its allowance.
	AutomodBudget *automod.Budget
	// AutomodSecondaryBudget is the same, for the secondary model checker.
	// Nil gets one created with the Server, which lives as long as the
	// process -- the property that matters.
	AutomodSecondaryBudget *automod.Budget

	// UploadFreeBytes replaces the free-space reading the upload floor is
	// checked against. Nil, which is what main passes, measures the real
	// volume. A test that is not about disk space sets it to an ample value so
	// the answer does not depend on how full the CI runner happens to be; a
	// test that is about disk space sets the value it needs.
	UploadFreeBytes func(path string) (uint64, error)

	// Hooks is the lifecycle-webhook dispatcher. Optional.
	Hooks *hooks.Dispatcher
	// Offload copies finished recordings to S3-compatible storage targets.
	// Optional: without it the storage routes still store targets, the
	// fetch route answers 503 and nothing is uploaded.
	Offload *offload.Service

	// Stream is the real-time events hub (GET /events). Optional.
	Stream *eventstream.Hub
	// OverlayGate is the chat overlay's display gate. Optional.
	OverlayGate *overlay.Gate
	// OBS is the OBS bridge. Optional. New installs the server as the
	// bridge's Actions, so the bridge acts through this server's own code.
	OBS *obsbridge.Bridge
	// Polls is the chat poll counter. Optional; the poll routes answer 503
	// without it.
	Polls *polls.Engine
	// Activity is the viewer-activity hub and ActivityGate the alerts overlay's
	// gate. Both optional; the activity routes answer 503 without the hub.
	Activity     *activityhub.Hub
	ActivityGate *overlay.ActivityGate

	// SetupCode is what POST /setup must be sent on an install with no admin.
	// Leaving it nil is safe in the only direction that matters: setup is then
	// refused, never opened. See auth.PrepareSetupCode.
	SetupCode *auth.SetupCode

	// Providers is the OAuth provider set every handler resolves through.
	//
	// Optional, and the zero value is what production passes: an unset Set
	// answers with the platforms' real hosts. It is here so a test can hand in
	// oauth.NewSet(oauth.WithBaseURL(srv.URL)) and have every platform call
	// this package makes land on its own stub -- which is the whole reason the
	// five function-pointer fields on Server no longer exist. See Server's own
	// providers field.
	Providers oauth.Set
	// ProviderOptions are applied after the server's own (X gate, quota meter)
	// when Providers is unset. A test aims the metered set at a stub with
	// oauth.WithBaseURL and oauth.WithMeteredHosts and still exercises the
	// production wiring.
	ProviderOptions []oauth.ProviderOption
}

// New creates the server.
func New(o Options) *Server {
	var s *Server
	// One provider set for the server's life, carrying X's Livestream gate from
	// the startup environment. A test that wants other hosts hands its own.
	if !o.Providers.Configured() {
		// Built metered: every YouTube Data API call these providers make is
		// charged to the server's one allowance, from the first call. s is
		// assigned below, before the set can be used.
		o.Providers = oauth.NewSet(append([]oauth.ProviderOption{
			oauth.WithXLivestream(o.Env.XLivestream),
			oauth.WithYouTubeMeter(func(cost int) { s.ytQuota().Spend(cost) }),
		}, o.ProviderOptions...)...)
	}
	// Config.Validate has already refused a malformed trustedProxies, so an
	// error here means a caller skipped it; loopback-only is the safe reading.
	extra, _ := o.Config.TrustedProxyPrefixes()
	proxies := auth.NewProxies(o.Config.TrustProxyHeaders, extra, func(peer string) {
		// Once per process. The deployment this catches -- nginx in another
		// container, or on another box, never listed -- would otherwise log
		// on every request, or worse, say nothing while every client behind
		// that proxy shares one throttle key.
		s.log.Warn("ignored X-Forwarded-* / X-Real-IP headers from a peer that is not a trusted proxy",
			"peer", peer,
			"cost", "OAuth redirect URIs show the internal http:// address and fail at the provider, the session cookie is not marked Secure, and every client behind the proxy shares one throttle key",
			"action", "if this is your reverse proxy, add its address to trustedProxies in config.yaml (nginx or Caddy on the Docker host appears as 172.17.0.1, not loopback)")
	})
	s = &Server{
		log:           o.Log,
		cfg:           o.Config,
		providers:     o.Providers,
		store:         o.DB,
		box:           o.Secrets,
		mgr:           o.Engine,
		bus:           o.Events,
		tls:           o.TLS,
		jobq:          o.Jobs,
		gov:           o.Governor,
		whisper:       o.Whisper,
		chat:          o.Chat,
		automodBudget: o.AutomodBudget,
		automodState:  automod.NewPersistent(),
		automodSecondaryBudget: func() *automod.Budget {
			if o.AutomodSecondaryBudget != nil {
				return o.AutomodSecondaryBudget
			}
			return automod.NewBudget()
		}(),
		hooks:           o.Hooks,
		uploadFreeBytes: o.UploadFreeBytes,
		offload:         o.Offload,
		stream:          o.Stream,
		overlayGate:     o.OverlayGate,
		obs:             o.OBS,
		polls:           o.Polls,
		activity:        o.Activity,
		activityGate:    o.ActivityGate,
		version:         o.Version,
		diag:            o.Diag,
		diagLevel:       o.DiagLevel,
		startedAt:       time.Now(),
		proxies:         proxies,
		logins:          auth.NewThrottle(),
		setups:          auth.NewThrottle(),
		xhooks:          newXFailLimiter(),
		setupCode:       o.SetupCode,
		kickKeys:        &chat.KickKeyFetcher{},
		sessions: auth.New(
			o.Secrets.Derive("session-jwt"),
			// ServesTLS, not the legacy tls.enabled: an install that writes
			// tls.mode explicitly leaves Enabled false, and reading it here
			// would drop the Secure flag from the session cookie on a server
			// that is genuinely terminating TLS.
			o.Config.ServesTLS(),
			proxies,
			// Session revocation. Reading it through the store rather than
			// caching it means a password change takes effect on the very next
			// request, with no window in which a revoked token still works.
			o.DB.TokenEpoch,
		),

		// Clip publishing (publish.go).
		env:            o.Env,
		publishGates:   publish.Gates{XPublish: o.Env.XPublish},
		publishConfirm: newConfirmBook(time.Now),
	}
	// nil for both probes means "ask the real environment and the real
	// filesystem", which is what a running server wants; the parameters exist
	// for internal/upgrade's own tests.
	s.upgradeMethod = upgrade.Detect(nil, nil)
	// An error here is not fatal and must not be. os.Executable fails on a few
	// exotic platforms and on a process whose binary has been unlinked, and
	// neither is a reason to refuse to serve — it is a reason to refuse to
	// UPGRADE, which is exactly what an empty path makes upgrade.PlanFor do.
	if p, err := os.Executable(); err == nil {
		s.execPath = p
	}
	// The broadcast-lifecycle coordinator. Built here rather than in main so
	// that everything it can reach is chosen in one place and is visible in one
	// expression -- a store, a provider set, a token refresher, an escalation
	// callback. Nothing about an engine, a process or a reconcile is available
	// to be passed in, which is the point.
	if o.DB != nil {
		s.lifecycle = newLifecycleCoordinator(o.Log, o.DB, o.Providers,
			s.tokenFor, s.escalateBroadcastFault)
		s.lifecycle.retokenFor = s.tokenForRejected
		s.lifecycle.announce = s.announceBroadcastPhase
		// X: the title its PUBLISH carries, and the chat adapter told the new
		// broadcast at once rather than after its poll.
		s.lifecycle.goLiveTitle = s.xGoLiveTitle
		s.lifecycle.pointChat = s.setXBroadcast
		// YouTube: the liveChatId of the broadcast polyemesis opens, and the install's allowance for the open.
		s.lifecycle.pointYouTubeChat = s.setYouTubeLiveChat
		s.lifecycle.quotaAfford = func(cost int) bool { return s.ytQuota().Afford(cost) }
		s.lifecycle.quotaPause = func() { s.ytQuota().Pause() }
		// A READ-ONLY PREDICATE, not a handle on the engine: it can only make
		// the coordinator wait, never stop or start anything. See
		// lifecycleCoordinator.airing.
		s.lifecycle.delivering = s.destinationDelivering
		s.lifecycle.airing = func(id int64) bool { return s.mgr != nil && s.mgr.DelayAiring(id) }
	}
	cs := db.DefaultSettings().Chat
	if s.store != nil {
		cs = s.youtubeQuota()
	}
	units, reserve := youtubeQuotaPair(cs)
	// Late-bound to the server's clock, so a test fixes the time of day instead
	// of racing Pacific midnight (R13).
	s.ytQuotaShared = chat.NewYouTubeQuota(units, reserve, s.clock)
	s.bindYouTubeClient()
	s.ytVideos = map[int64]ytLiveVideo{}
	if o.DB != nil {
		s.audience = s.newAudienceSampler()
		s.rollover = newRolloverCoordinator(o.Log, o.DB, rolloverHost{
			tokenFor:    s.tokenFor,
			restart:     s.restartDestinationForRollover,
			delivering:  s.destinationDelivering,
			announce:    s.publishRollover,
			chatNotice:  s.sendRolloverNotice,
			twitchStart: s.twitchStreamStart,
			youtube:     youtubeRolloverFrom(o.Providers),
		})
	}
	if s.obs != nil {
		s.obs.SetActions(s.OBSActions())
	}
	// A platform whose activity rides its chat connection is listed in
	// GET /activity/sources by asking the chat hub (activity_wiring.go).
	if s.activity != nil && s.chat != nil {
		s.activity.AddStatusProvider(chatActivityStatuses(s.chat))
	}
	// Read (and, for a file from before the token was sealed, rewrite) the
	// playout sidecar now rather than on the first request, so an install
	// nobody visits still has no plaintext token on disk after an upgrade.
	if s.cfg.DataDir != "" {
		s.playoutStore().load()
	}
	// A scheduled start gets a fresh Facebook key like a clicked one. See
	// facebook_fresh_key.go.
	if s.mgr != nil {
		s.mgr.SetStartPrep(s.prepareDestinationStarts)
		// The stop-on-ingest-loss fallback: each engine decides, this stops.
		s.mgr.SetIngestLossHandler(s.ingestLossStop)
	}
	return s
}

// Handler builds the router.
//
// IT REGISTERS NOTHING ITSELF, and that is a load-bearing property rather than
// a style choice. Every registration goes through registerRoutes, which takes a
// chi.Router INTERFACE, so the route-coverage ledger can hand it a recorder and
// derive the population it reconciles from the registrations this build makes
// instead of from chi.Walk plus a hand-written list of everything the walk
// cannot see. chi.Walk is complete over the routing TRIE and the trie is not the
// mux: r.NotFound and the method-not-allowed terminal are invisible to it, and
// until now the only record that they exist was a slice of probes somebody
// remembered to write.
//
// TestHandlerRegistersOnlyThroughTheRecordedSeam reads this function's AST and
// fails if a registration call appears here, because a route registered on the
// mux directly is a route the recorder cannot see -- which is the same hole one
// level in.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	s.registerRoutes(r)
	return r
}

// registerRoutes is Handler's body, taking the router as an interface so that
// the enumeration authority can be a recorder rather than a walk. See Handler.
func (s *Server) registerRoutes(r chi.Router) {
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	r.Use(s.requestLogger)
	// Applies to the embedded UI and the HLS preview as well as the API, which
	// is the point: the CSP only protects the pages the browser renders.
	r.Use(securityHeaders(s.cfg.ResolvedTLSMode(), s.cfg.TLS.HSTS))
	// After the logger and the headers, so a switched-off /mcp is logged and
	// headed exactly as an unknown path is; before routing, so it covers every
	// method. See mcp_access.go. notFound is filled in at the bottom of this
	// function, where the router's own not-found handler is chosen.
	var notFound http.Handler
	r.Use(s.mcpGate(&notFound))

	// Policy is declared on the registrations below and published when the
	// router is complete; see route_policy.go.
	rt := newRouteRecorder(s)
	defer rt.publish(&s.policy)
	top, api := rt.under(""), rt.under(apiBase)

	r.Route(apiBase, func(r chi.Router) {
		// --- unauthenticated ---
		r.Get("/setup", s.handleSetupStatus)
		r.Post("/setup", s.handleSetup)
		r.Post("/auth/login", s.handleLogin)
		// Not a constant any more; see handleHealth for what it now measures
		// and why only some of it can answer 503.
		api.Get(r, "/health", s.handleHealth, logSkip)
		// Sessionless on purpose: in selfsigned mode the browser will not let
		// the user reach the login form until this CA is installed. See
		// handleDownloadCA for the full argument.
		r.Get("/tls/ca", s.handleDownloadCA)

		// The public player's two reads. Unauthenticated by necessity — a
		// viewer has no account — but not unguarded: both run the playout
		// access check, which refuses unless playout is enabled, public, and
		// either open or presented with the playback token. See playout.go.
		r.Get("/playout/public", s.handlePlayoutPublic)
		r.Get("/playout/poster.jpg", s.handlePlayoutPoster)
		// The player's own reports, and the offline card's clip. The same
		// gate again: a beacon for a stream that is not published is a 404,
		// and one without the token a 401. See playout_player.go.
		api.Post(r, strings.TrimPrefix(playoutBeaconPath, apiBase), s.handlePlayoutBeacon, logSkipUnless5xx)
		r.Get("/playout/offline-clip", s.handlePlayoutOfflineClip)

		// --- authenticated ---
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			// After requireAuth, which is what puts the principal in the
			// context, and before everything else: a read-scoped token is
			// refused here rather than in any handler. See requireScope.
			r.Use(s.requireScope)
			r.Use(s.requireCSRF)

			r.Post("/auth/logout", s.handleLogout)
			r.Get("/auth/me", s.handleMe)
			// Test connection for a pairing client: what this token is and may do.
			// See connection_check.go.
			r.Get("/auth/connection", s.handleConnectionCheck)

			// The onboarding tour's "have I already been offered this".
			//
			// Read is a plain GET, so a read-scoped token may ask. There is
			// nothing to protect in the answer: it is one timestamp about a
			// popover, and refusing it would be the sort of denial that teaches
			// nobody anything.
			//
			// The WRITE is admin-scoped, and it is admin-scoped BY
			// CONSTRUCTION rather than by a list: requireScope refuses every
			// non-GET to a read token unless the pattern is in
			// the readWrite flag, and this one deliberately is not. A
			// read-only credential must not be able to mutate user state,
			// however small that state is -- "it is only a boolean" is the
			// argument that ends with a read token turning off a warning
			// somebody else needs.
			r.Get("/tour", s.handleTourState)
			r.Post("/tour/complete", s.handleTourComplete)

			// --- session only ---
			//
			// A signed-in browser reaches these; an API token does not, and the
			// group is where that is enforced rather than merely described.
			//
			// #140 is why it exists. The media writes below used to sit in the
			// plain authenticated group under a comment stating that a token
			// could not reach them, which was false the day it was written:
			// requireCSRF passes token principals through on purpose, so the
			// only thing standing between a leaked token and an arbitrary file
			// on the server's disk was a sentence. The three token routes were
			// genuinely enforced, by an `if !requireSession(...)` at the top of
			// each handler -- a pattern that protects the handlers that
			// remember it and nothing else, which is precisely how the media
			// routes came to be added without one.
			//
			// So membership of this group is now the whole statement. Adding a
			// route here makes it session-only; adding one outside does not
			// silently make it token-reachable-but-documented-otherwise,
			// because there is no longer a claim anywhere except this block.
			r.Group(func(r chi.Router) {
				r.Use(s.requireSession)

				// Minting and revoking. A token that can mint tokens makes
				// revocation meaningless -- the operator deletes the one they
				// know about while the holder has quietly issued three more.
				// The list is here too: it is the operator's inventory of
				// credentials, and automation has no reason to enumerate it.
				r.Get("/auth/tokens", s.handleListAPITokens)
				r.Post("/auth/tokens", s.handleCreateAPIToken)
				r.Delete("/auth/tokens/{id}", s.handleRevokeAPIToken)
				// Chat overlays. Session-only for the reason tokens are: each
				// overlay carries a credential, and minting, reading back or
				// rotating one is the operator's business, not automation's.
				r.Get("/overlays", s.handleListOverlays)
				r.Post("/overlays", s.handleCreateOverlay)
				r.Put("/overlays/{id}", s.handleUpdateOverlay)
				r.Delete("/overlays/{id}", s.handleDeleteOverlay)
				r.Post("/overlays/{id}/key", s.handleRotateOverlayKey)
				r.Delete("/overlays/{id}/key", s.handleRevokeOverlayKey)
				// AI assistant access (MCP). Session-only so that no API
				// token -- an admin one included -- can switch MCP on for
				// itself. See mcp_access.go.
				r.Get("/mcp/access", s.handleGetMCPAccess)
				r.Put("/mcp/access", s.handlePutMCPAccess)

				// The password. handleChangePassword already demands the
				// CURRENT password, so a token alone could never have changed
				// it, but that is an incidental defence sitting inside a
				// handler rather than a stated rule: the account credential is
				// not something a machine credential gets to touch, and after
				// #140 the difference between "cannot in practice" and "is
				// refused by the router" is one this file takes seriously.
				r.Post("/auth/password", s.handleChangePassword)

				// Media WRITES. The bytes and the filename both come from the
				// caller, which is the shape SECURITY.md's path-confinement
				// section exists for, and a credential built for unattended
				// automation should not be able to fill the volume the database
				// and the recorder live on.
				//
				// GET /media is deliberately NOT here. Listing what is already
				// stored is exactly what automation is for, and it is the read
				// the narrowed wording in SECURITY.md and docs/API.md now
				// promises: a token can list media, and cannot write it.
				r.Post("/media", s.handleUploadMedia)
				r.Delete("/media/{name}", s.handleDeleteMedia)
				// Re-inspecting a stored upload (#202). A WRITE, and here
				// rather than beside GET /media, because it replaces the
				// record that playlistUploadProblems and
				// pullSourceUploadProblems both gate saves on. See
				// handleVerifyMedia.
				r.Post("/media/{name}/verify", s.handleVerifyMedia)

				// Replacing the server's own binary, and putting the previous
				// one back. #149 added these calling requireSession from
				// inside the handler, for the reason the group's opening
				// paragraph gives: requireCSRF passes a token-authenticated
				// request straight through by design, so membership of the
				// merely-authenticated group would have left a leaked token
				// able to overwrite the binary. That reasoning is right and
				// the placement was the pre-#140 one -- a check the handler
				// remembers rather than a rule the router imposes. Here the
				// router imposes it. GET /upgrade/plan stays outside: reading
				// what an upgrade WOULD do is a read.
				r.Post("/upgrade/stage", s.handleUpgradeStage)
				r.Post("/upgrade/rollback", s.handleUpgradeRollback)

				// PUT /settings/automod-key is deliberately NOT here, and the
				// question was asked rather than skipped. It seals a
				// third-party API key, which sounds like credential management
				// until you notice that PUT /platforms/credentials/{platform}
				// does the same thing for every streaming platform and stays
				// token-reachable. Sealing a key an operator pasted is a
				// settings write like the others; what should gate it is the
				// token's scope (#104), not this group, and pulling one of the
				// two in here would leave a rule no reader could restate.
			})

			r.Get("/system", s.handleSystem)

			// DEBUG MODE. The toggle and the export sit at deliberately
			// different weights: recording changes only what THIS box writes
			// down and discloses nothing, so the session is enough. The export
			// mints an artefact meant to LEAVE the machine for somebody who does
			// not have it, so it is a POST -- audited, CSRF-covered, and not
			// reachable by a prefetching browser, which would otherwise put an
			// entry in the audit trail every time something speculatively
			// fetched a link and make the trail useless for its one question.
			r.Get("/debug", s.handleGetDebug)
			r.Put("/debug", s.handleSetDebug)

			// THE EXPORT IS SESSION-ONLY; THE READ AND THE TOGGLE ARE NOT.
			//
			// The earlier comment here argued an admin token should pass because
			// "an admin token is admin", and the audit entry was the control. That
			// is a defensible rule and it is not the one the rest of this file
			// follows: /upgrade/stage, /auth/tokens and /media are all inside
			// requireSession precisely so a machine credential cannot perform the
			// irreversible or the disclosing without a human present. This route
			// mints a copy of the server's own logs to send to somebody else,
			// which is the largest disclosure in the product, and it sat outside.
			//
			// The split is deliberate: GET /debug and PUT /debug stay
			// token-reachable so a dashboard can read state and an automation can
			// start a capture. Taking the FILE needs a session.
			r.Group(func(r chi.Router) {
				r.Use(s.requireSession)
				r.Post("/debug/export", s.handleExportDebug)
			})
			// Authenticated on purpose: the build number is a fingerprint, and
			// an unauthenticated scanner should not get to read it. The check
			// is a POST so requireCSRF covers it and no prefetching browser
			// can reach out to GitHub on the operator's behalf.
			r.Get("/version", s.handleVersion)
			api.Post(r, "/version/check", s.handleCheckUpdate, readWrite)
			// Acting on what the check found. Separate from /version on
			// purpose: the plan probes whether the install directory is
			// writable BY CREATING A FILE IN IT, and /version is read by the
			// update banner on every page load. See handleUpgradePlan.
			//
			// The two MUTATING routes are registered in the session-only group
			// above, not here: being inside this group is NOT enough --
			// requireCSRF passes a token-authenticated request straight
			// through, by design, so a leaked API token would otherwise be
			// able to replace the server's own binary. See upgrade.go.
			r.Get("/upgrade/plan", s.handleUpgradePlan)
			r.Get("/status", s.handleStatus)
			r.Get("/source", s.handleSource)
			// What each incoming track is. Per-ingest, not per-destination:
			// the feed is the same feed whoever is listening to it.
			//
			// requireSource, like every mutation below that reaches a
			// pipeline: there is no feed to describe the tracks of. See
			// requireSource.
			api.Put(r, "/source/annotations", s.handlePutAnnotations, needsSource)
			// Manual failover. The tier's return mode defaults to manual, so
			// this is how a broadcast leaves a slate.
			api.Post(r, "/failover/source", s.handleSwitchSource, needsSource)
			// Per-item playlist readiness. Its own GET rather than a field on
			// the settings blob -- see handlePlaylistStatus.
			r.Get("/failover/playlist", s.handlePlaylistStatus)
			r.Get("/stats", s.handleStats)
			r.Get("/levels", s.handleLevels)

			r.Get("/settings", s.handleGetSettings)
			r.Put("/settings", s.handlePutSettings)
			// The Record key's switch: one install-wide bit, written on its own so
			// the key never reads and rewrites the whole document. GET is readable;
			// POST is admin by method. See recording_toggle.go.
			r.Get("/recording", s.handleGetRecording)
			r.Post("/recording", s.handleSetRecording)
			// Its own route because the password must never travel outward in
			// the settings blob -- see handlePutMQTTPassword.
			r.Put("/settings/mqtt-password", s.handlePutMQTTPassword)

			// The OBS bridge (#16). See obs.go. The configuration and its
			// password are settings writes like the MQTT pair above, reachable
			// by an admin token. /obs/events is the one route an "obs"-scoped
			// token reaches (the obsScope flag): the OBS script's way in.
			r.Get("/obs", s.handleGetOBS)
			r.Put("/obs", s.handlePutOBS)
			r.Put("/obs/password", s.handlePutOBSPassword)
			api.Post(r, "/obs/events", s.handleOBSEvent, obsScope)

			r.Get("/tls", s.handleTLSStatus)
			// What Let's Encrypt would need from this host, checked against
			// this host. Authenticated, unlike /tls/ca above: it reads the
			// configuration and makes a DNS query, neither of which a stranger
			// gets to ask for. See acme_preflight.go.
			r.Get("/tls/acme-preflight", s.handleACMEPreflight)

			// The platform registry: ingest servers, encoder ceilings and
			// codecs, so the operator picks "Twitch" instead of typing a URL.
			// Static data, but authenticated like everything else here --
			// there is no reason for an unauthenticated caller to enumerate
			// what this install can publish to.
			r.Get("/services", s.handleListServices)

			// The two READS stay open: destinations.source_id is nullable and
			// a row can outlive the reconcile that would have started it, so
			// there is a real listing to render on an install with no engine
			// -- and a page that 503s is a page that cannot explain itself.
			// Every WRITE below reconciles a pipeline that does not exist.
			r.Get("/destinations", s.handleListDestinations)
			api.Post(r, "/destinations", s.handleCreateDestination, needsSource)
			// chi matches the static segment ahead of {id}, so this does not
			// collide with the destination routes below.
			//
			// Order is display state and deliberately does NOT reconcile (see
			// handleReorderDestinations), so it needs no programme either.
			r.Put("/destinations/order", s.handleReorderDestinations)
			// Read-only preview of what stop and stop-all would end. Reads the
			// recorded phase and makes no platform call. See destinations_stop_impact.go.
			api.Get(r, "/destinations/stop-impact", s.handleStopImpact, needsSource)
			// The bulk pair, beside the per-destination controls they drive.
			// Static segments again, so they do not collide with {id} below.
			//
			// Same requireSource as /destinations/{id}/start and /stop: they
			// are those routes, run once per row, and they reconcile after
			// every one of them. See destinations_bulk.go -- and read its
			// header before touching them, because "stop all" ends every
			// YouTube broadcast on the install and that is not visible from
			// here.
			api.Post(r, "/destinations/start-all", s.handleStartAllDestinations, needsSource)
			api.Post(r, "/destinations/stop-all", s.handleStopAllDestinations, needsSource)
			// Dump every delayed destination of a programme (#11 follow-up):
			// confirm required, scoped by ?source= as stop-all is. See
			// destinations_delay_dump.go.
			api.Post(r, "/destinations/delay/dump-all", s.handleDumpAllDelays, needsSource)
			r.Get("/destinations/{id}", s.handleGetDestination)
			api.Put(r, "/destinations/{id}", s.handleUpdateDestination, needsSource)
			api.Delete(r, "/destinations/{id}", s.handleDeleteDestination, needsSource)
			// Live gain and mute for one track. Persists first, then reconciles; the
			// response says whether the change went live or restarted. See
			// destinations_track_gain.go.
			api.Post(r, "/destinations/{id}/tracks/{track}/gain", s.handleSetTrackGain, needsSource)
			api.Post(r, "/destinations/{id}/start", s.handleStartDestination, needsSource)
			api.Post(r, "/destinations/{id}/stop", s.handleStopDestination, needsSource)
			api.Post(r, "/destinations/{id}/restart", s.handleRestartDestination, needsSource)
			// Dump the newest part of one destination's broadcast delay and stay
			// on the air. The dumped programme never airs; the delay stays
			// shorter until the destination next starts.
			api.Post(r, "/destinations/{id}/delay/dump", s.handleDumpDestinationDelay, needsSource)
			api.Post(r, "/destinations/{id}/refresh-key", s.handleRefreshKey, needsSource)
			// Twitch only: send a few seconds with bandwidthtest=true to see
			// whether the key is accepted. Declared as /start is, because it
			// publishes with the stream key. See destinations_keytest.go.
			api.Post(r, "/destinations/{id}/test-key", s.handleTestStreamKey, needsSource)

			// YouTube paired vertical (#7): the 9:16 companion of a horizontal broadcast. See
			// youtube_vertical.go. The status read is a GET; create and confirm are POSTs.
			api.Post(r, "/destinations/{id}/youtube-vertical", s.handleCreateYouTubeVertical, needsSource)
			api.Get(r, "/destinations/{id}/youtube-vertical", s.handleYouTubeVerticalStatus, readDenied)
			api.Post(r, "/destinations/{id}/youtube-vertical/confirm", s.handleConfirmYouTubeVertical, needsSource)
			// Planned rollover (#19): the platform caps, one destination's countdown and settings, and a manual rollover.
			r.Get("/rollover/limits", s.handleListRolloverLimits)
			api.Get(r, "/destinations/{id}/rollover", s.handleGetRollover, needsSource)
			api.Put(r, "/destinations/{id}/rollover", s.handleSaveRollover, needsSource)
			api.Post(r, "/destinations/{id}/rollover/run", s.handleRunRollover, needsSource)

			// Expert mode: hand-edited FFmpeg arguments for one destination.
			// Preview and dry-run are POSTs because they carry a candidate
			// edit in the body, not because they change anything — neither
			// writes. See expert.go.
			//
			// The three that write nothing carry no requireSource, and get
			// their refusal from destinationBaseArgv instead: they resolve a
			// command against the RUNNING process list, so the sentence is the
			// same one and it arrives from the helper that actually needed the
			// engine. The two that save carry the middleware as well, because
			// they reconcile afterwards.
			//
			// SESSION-ONLY (poka-yoke audit 2026-11-04). An FFmpeg argv can
			// write and read files on this box, so an admin-scoped API token
			// that could save one was shell-adjacent access with no human
			// present. No token consumer uses these -- there is no MCP tool for
			// them, and neither the Stream Deck plugin nor the OBS bridge
			// touches them -- so the route table now says so, the same way it
			// does for /media uploads and /upgrade/stage. checkExpertArgs'
			// refusals still apply to the signed-in operator.
			r.Group(func(r chi.Router) {
				r.Use(s.requireSession)
				api.Get(r, routeDestinationExpert, s.handleGetExpert, readDenied)
				api.Put(r, routeDestinationExpert, s.handlePutExpert, needsSource)
				api.Delete(r, routeDestinationExpert, s.handleDeleteExpert, needsSource)
				api.Post(r, "/destinations/{id}/expert/preview", s.handlePreviewExpert, readDenied)
				r.Post("/destinations/{id}/expert/dry-run", s.handleDryRunExpert)
			})

			// Sources: the multi-programme endpoints. Placed before renditions
			// because a rendition belongs to a source, which is the order the
			// UI needs to build its forms in too.
			r.Get("/sources", s.handleListSources)
			r.Post("/sources", s.handleCreateSource)
			r.Get("/sources/{id}", s.handleGetSource)
			r.Put("/sources/{id}", s.handleUpdateSource)
			r.Delete("/sources/{id}", s.handleDeleteSource)
			r.Post("/sources/{id}/token", s.handleRotateSourceToken)

			// Automod. Its CONFIG rides inside Settings, so GET/PUT /settings
			// already carries the matrix, rules and model options; only the
			// derived matrix, model spend and the sealed key need endpoints.
			r.Get("/automod/matrix", s.handleAutomodMatrix)
			r.Get("/automod/stats", s.handleAutomodStats)
			r.Put("/settings/automod-key", s.handlePutAutomodKey)
			// The Test button. SESSION-ONLY, like /debug/export: it is the
			// one route that unseals a model key and sends it out of the
			// process, so no API token -- admin or not -- may drive it
			// without a human present. keyMayGoTo bounds where the key goes;
			// this bounds who can make it go.
			r.Group(func(r chi.Router) {
				r.Use(s.requireSession)
				r.Post("/automod/test", s.handleAutomodTest)
				// The test box for the pack. Offline and stateless, but SESSION-ONLY
				// too (spec 7.3): it answers from the operator's own rule names and
				// pack policy, which no write-scoped API token has a need to read.
				r.Post("/automod/explain", s.handleAutomodExplain)
				r.Post("/storage/targets/test", s.handleTestStorageTarget)

				// Clip publishing (Wave 4 #5c). SESSION-ONLY, and that is the
				// whole of "nothing publishes without a click": no token
				// scope reaches these, and there is no MCP tool for them.
				r.Get("/publish/targets", s.handlePublishTargets)
				r.Post("/publish/prepare", s.handlePreparePublish)
				r.Post("/publish", s.handlePublish)
				r.Get("/publish/{id}", s.handleGetPublication)
			})

			// The read half of media. POST /media and DELETE /media/{name} are
			// in the session-only group above, which is the fix for #140; this
			// listing stays reachable by an API token on purpose.
			r.Get("/media", s.handleListMedia)

			r.Get("/renditions", s.handleListRenditions)
			api.Post(r, "/renditions", s.handleCreateRendition, needsSource)
			// Static segment first, same as /destinations/order above.
			r.Get("/renditions/presets", s.handleRenditionPresets)
			// The font picker for text overlays. A listing rather than a
			// compiled-in list, because operators add their own fonts.
			r.Get("/fonts", s.handleListFonts)
			r.Get("/renditions/{id}", s.handleGetRendition)
			// #661: the platform comparison, where the rendition is CHOSEN.
			// Read-only and query-parameterised because the dialog asks before
			// the destination exists.
			r.Get("/renditions/{id}/concerns", s.handleRenditionConcerns)
			api.Put(r, "/renditions/{id}", s.handleUpdateRendition, needsSource)
			api.Delete(r, "/renditions/{id}", s.handleDeleteRendition, needsSource)
			api.Post(r, "/renditions/{id}/restart", s.handleRestartRendition, needsSource)

			// Which encoders this FFmpeg actually registers, so the rendition
			// editor cannot offer one that would only fail once a stream is live.
			r.Get("/encoders", s.handleListEncoders)

			// Both compile against the tracks NOW ARRIVING, which is what
			// makes them refuse rather than answer: with no ingest, Compile
			// falls back to routing.DefaultSource()'s six placeholder tracks
			// and the operator is shown a filter graph for a stream that does
			// not exist. The catalogue in between is static and answers.
			api.Post(r, "/routing/compile", s.handleCompileRouting, needsSource|readWrite)
			r.Get("/routing/presets", s.handleListPresets)
			api.Post(r, "/routing/presets/{preset}", s.handleApplyPreset, needsSource)
			// The compile above stores nothing. This one stores the preset on
			// the programme's destinations and reconciles, by a destination
			// PUT's rules: see routing_preset_apply.go.
			api.Post(r, "/routing/presets/{preset}/apply", s.handleApplyPresetToProgramme, needsSource)

			// Playout administration. The media itself is served outside this
			// group; only the configuration and the operator's view of it are
			// behind a session.
			r.Get("/playout", s.handleGetPlayout)
			r.Put("/playout/publish", s.handlePutPlayoutPublish)
			r.Post("/playout/token", s.handleRotatePlayoutToken)
			r.Post("/playout/analytics/reset", s.handleResetPlayoutAnalytics)

			r.Get("/recordings", s.handleListRecordings)
			r.Get("/recordings/usage", s.handleRecordingUsage)
			// Stems live on disk beside the masters rather than in the index,
			// so they are listed by name; the static segment beats {id} the
			// same way /destinations/order does.
			r.Get("/recordings/stems", s.handleListStems)
			r.Delete("/recordings/{id}", s.handleDeleteRecording)

			// Background work. Every heavy post-production task is a queued
			// job governed by a resource policy that yields to the stream, so
			// this is where an operator sees the CPU tradeoff and changes it.
			// Static segments precede {id} for the reason /destinations/order
			// does. See jobs.go.
			r.Get("/jobs", s.handleListJobs)
			r.Get("/jobs/overview", s.handleJobsOverview)
			r.Get("/jobs/policy", s.handleGetJobPolicy)
			r.Put("/jobs/policy", s.handlePutJobPolicy)
			r.Post("/jobs/pause", s.handlePauseJobs)
			r.Post("/jobs/resume", s.handleResumeJobs)
			r.Post("/jobs/purge", s.handlePurgeJobs)
			r.Get("/jobs/{id}", s.handleGetJob)
			r.Delete("/jobs/{id}", s.handleDeleteJob)
			r.Post("/jobs/{id}/cancel", s.handleCancelJob)
			r.Post("/jobs/{id}/retry", s.handleRetryJob)
			// "Run it anyway": releases one job from the governor's gates
			// without changing the policy for every other job of its kind.
			r.Post("/jobs/{id}/release", s.handleReleaseJob)

			// The media library: sessions, transcripts and the full-text
			// search over them. See library.go.
			r.Get("/library", s.handleLibrary)
			api.Get(r, "/library/search", s.handleSearchTranscripts, readDenied)
			r.Post("/library/sessions", s.handleCreateLibrarySession)
			r.Post("/library/sessions/regroup", s.handleRegroupSessions)
			r.Get("/library/sessions/{id}", s.handleGetLibrarySession)
			r.Put("/library/sessions/{id}", s.handleUpdateLibrarySession)
			r.Delete("/library/sessions/{id}", s.handleDeleteLibrarySession)
			r.Get("/library/recordings/{id}", s.handleGetLibraryRecording)
			r.Put("/library/recordings/{id}", s.handleUpdateLibraryRecording)
			api.Get(r, "/library/recordings/{id}/transcript", s.handleGetTranscript, readDenied)
			api.Get(r, "/library/recordings/{id}/transcript/export", s.handleExportTranscriptCaptions, readDenied)
			r.Delete("/library/recordings/{id}/transcript", s.handleDeleteTranscript)
			r.Put("/library/recordings/{id}/speaker", s.handleSetTranscriptSpeaker)
			// Submitting the work the library page offers. One route per
			// kind's name rather than a body field, so an unknown kind is a
			// 404 from the router instead of a validation error.
			r.Post("/library/recordings/{id}/jobs/{kind}", s.handleSubmitRecordingJob)
			// Derived media: the proxy the inline player uses, the poster, the
			// contact sheet, the scrub sprites. A GET, so requireCSRF passes
			// it through and a plain <video src> can reach it — which it has
			// to, because a media element attaches no headers of its own.
			api.Get(r, routeLibraryMedia, s.handleLibraryMedia, readDenied)
			r.Post("/library/recordings/{id}/offload/retry", s.handleRetryRecordingOffload)

			// The clip editor: keyframe-accurate lossless cuts out of a
			// recording already on disk. Deliberately NOT under /clips, which
			// is the live ring buffer and a different feature entirely; see
			// the file comment in clips.go. Planning is a POST because it
			// carries a candidate cut in the body, not because it writes —
			// nothing here runs FFmpeg, the export is a queued job.
			r.Get("/clipper/recordings/{id}", s.handleClipSource)
			api.Get(r, "/clipper/recordings/{id}/keyframes", s.handleClipKeyframes, readDenied)
			api.Get(r, "/clipper/recordings/{id}/transcript", s.handleClipTranscript, readDenied)
			r.Post("/clipper/recordings/{id}/plan", s.handleClipPlan)
			r.Post("/clipper/recordings/{id}/export", s.handleClipExport)
			// Highlight suggestions (Wave 4 #5a). The scan is a job that stores
			// suggestions and cuts nothing; Accept is the only route here that
			// creates a clip, through the same submit path as /export.
			r.Post("/clipper/recordings/{id}/highlights/scan", s.handleScanHighlights)
			api.Get(r, "/clipper/recordings/{id}/highlights", s.handleListHighlights, readDenied)
			r.Post("/clipper/highlights/{id}/accept", s.handleAcceptHighlight)
			r.Post("/clipper/highlights/{id}/dismiss", s.handleDismissHighlight)
			// Saved vertical-export layouts and caption styles (Wave 4 #5b).
			api.Get(r, "/clipper/templates", s.handleListClipTemplates, readDenied)
			r.Post("/clipper/templates", s.handlePutClipTemplate)
			r.Delete("/clipper/templates/{id}", s.handleDeleteClipTemplate)

			// Alerting: webhook rules and the test button that is the only
			// reason anybody believes a webhook works.
			r.Get("/alerts/meta", s.handleAlertsMeta)
			r.Get("/alerts/rules", s.handleListAlertRules)
			r.Post("/alerts/rules", s.handleCreateAlertRule)
			r.Get("/alerts/rules/{id}", s.handleGetAlertRule)
			r.Put("/alerts/rules/{id}", s.handleUpdateAlertRule)
			r.Delete("/alerts/rules/{id}", s.handleDeleteAlertRule)
			r.Post("/alerts/rules/{id}/test", s.handleTestAlertRule)

			// Lifecycle webhooks. Same authenticated group as the alert rules,
			// and /meta before /{id} so chi cannot read "meta" as an id.
			r.Get("/hooks/meta", s.handleHooksMeta)
			r.Get("/hooks", s.handleListHooks)
			r.Post("/hooks", s.handleCreateHook)
			r.Get("/hooks/{id}", s.handleGetHook)
			r.Put("/hooks/{id}", s.handleUpdateHook)
			r.Delete("/hooks/{id}", s.handleDeleteHook)
			// POST despite reading nothing: it makes an outbound call to a
			// third party, so it is neither safe nor idempotent, and POST puts
			// it behind requireCSRF with the rest of the state-changing group.
			r.Post("/hooks/{id}/test", s.handleTestHook)
			r.Get("/hooks/{id}/deliveries", s.handleHookDeliveries)

			// S3-compatible storage targets for recording offload. See
			// storage.go. The secret is write-only; a read token gets the
			// read-safe view. The Test route is in the session-only group with
			// /automod/test, because it unseals the secret and sends it out.
			r.Get("/storage/targets", s.handleListStorageTargets)
			r.Post("/storage/targets", s.handleCreateStorageTarget)
			r.Get("/storage/targets/{id}", s.handleGetStorageTarget)
			r.Put("/storage/targets/{id}", s.handleUpdateStorageTarget)
			r.Delete("/storage/targets/{id}", s.handleDeleteStorageTarget)
			// Retry now: failed and stuck items go back in the queue.
			r.Post("/storage/targets/{id}/retry", s.handleRetryStorageTarget)

			// Scheduling. /runs is what the last sweep did, which is where a
			// skipped occurrence gets explained.
			r.Get("/schedules", s.handleListSchedules)
			r.Post("/schedules", s.handleCreateSchedule)
			r.Get("/schedules/runs", s.handleScheduleRuns)
			r.Get("/schedules/{id}", s.handleGetSchedule)
			r.Put("/schedules/{id}", s.handleUpdateSchedule)
			r.Delete("/schedules/{id}", s.handleDeleteSchedule)

			// Recurring broadcast templates (#18): the event a start schedule creates ahead of each
			// show, and the calendar that lists and skips the occurrences. The sweep is recurring.go.
			r.Get("/schedules/{id}/template", s.handleGetBroadcastTemplate)
			r.Put("/schedules/{id}/template", s.handleSaveBroadcastTemplate)
			r.Delete("/schedules/{id}/template", s.handleDeleteBroadcastTemplate)
			r.Put("/schedules/{id}/template/thumbnail", s.handleSetBroadcastThumbnail)
			r.Get("/recurring/occurrences", s.handleListOccurrences)
			r.Post("/recurring/occurrences/{id}/skip", s.handleSkipOccurrence)
			r.Post("/recurring/occurrences/{id}/title", s.handleOccurrenceTitle)

			// The rolling clip buffer, and the split down the middle of it.
			//
			// The LISTING is files on disk under recordings/clips, one
			// directory per install, so it outlives the programme that
			// captured them and stays open. The two that act on the ring
			// buffer are guarded: capturing from a buffer that does not exist,
			// or reporting a buffer switched on when nothing is running, is a
			// 200 for something that did not happen.
			//
			// THE DELETE WAS THE ARGUABLE ONE and it is on the file side, with
			// the argument recorded because it was first decided the other
			// way. Guarding it left an install with no source able to list and
			// download clips it could never remove -- and after the last-source
			// delete becomes possible, a box with a full clips directory would
			// have had no API that could clear it and no remedy but a shell.
			// That is the opposite of the ruling three routes up on
			// DELETE /recordings/{id}, for material that outlives its
			// programme in exactly the same way.
			//
			// The capturer stays authoritative while there IS one, which is
			// the reason the guard looked right: with a buffer running the
			// capturer owns the index the listing comes from, and a delete
			// going around it while the ring is evicting is the race
			// Engine.DeleteClip exists to serialise. So the handler prefers
			// the engine and falls back to the directory, exactly as the
			// listing and the download already do.
			r.Get("/clips", s.handleListClips)
			api.Post(r, "/clips", s.handleCaptureClip, needsSource)
			api.Put(r, "/clips/buffer", s.handleSetClipBuffer, needsSource)
			r.Delete("/clips/{name}", s.handleDeleteClip)

			// Loudness compliance: the READ is the meters page, which answers
			// with no measurements; the PUT switches a monitor on inside a
			// running pipeline.
			r.Get("/loudness", s.handleLoudness)
			api.Put(r, "/loudness", s.handleSetLoudnessMonitor, needsSource)

			r.Get("/processes", s.handleListProcesses)
			r.Get("/processes/{name}/logs", s.handleProcessLogs)
			r.Get("/timeline", s.handleListTimeline)
			// The real-time events API (SSE). In this group, not beside /ws,
			// because it needs nothing /ws is carved out for: EventSource sends
			// the cookie on an ordinary GET, which requireCSRF lets through,
			// and curl sends a bearer token. A read token is welcome; what it is
			// sent is decided per event by the catalogue (internal/eventstream).
			r.Get("/events", s.handleEvents)

			r.Get("/platforms/presets", s.handlePlatformPresets)
			r.Get("/platforms/capabilities", s.handlePlatformCapabilities)
			r.Get("/platforms/registry", s.handlePlatformRegistry)
			r.Get("/platforms/guides", s.handlePlatformGuides)
			r.Get("/platforms/credentials", s.handleListCreds)
			r.Put("/platforms/credentials/{platform}", s.handlePutCreds)
			// POST rather than GET despite reading nothing: it makes an
			// outbound call to a third party, so it is neither safe nor
			// idempotent, and POST puts it behind requireCSRF with the rest of
			// the state-changing group.
			r.Post("/platforms/credentials/{platform}/check", s.handleCheckCreds)
			// The device code flow, for a box with no registrable callback.
			// POST for the same two reasons /check is: both make an outbound
			// call to a third party, so neither is safe or idempotent, and
			// POST puts them behind requireCSRF. The poll is a POST rather
			// than a GET despite reading a result, because it REDEEMS a
			// one-time code and, on the poll that succeeds, stores a connected
			// account -- the same reasoning that keeps the OAuth callback out
			// of the method-shaped scope rule. See device_flow.go.
			r.Post("/platforms/credentials/{platform}/device", s.handleStartDeviceAuth)
			r.Post("/platforms/credentials/{platform}/device/poll", s.handlePollDeviceAuth)
			r.Delete("/platforms/credentials/{platform}", s.handleDeleteCreds)
			r.Get("/platforms/accounts", s.handleListAccounts)
			r.Delete("/platforms/accounts/{id}", s.handleDeleteAccount)
			// Live viewer count, for the platforms that publish one. Absent is
			// a 200 saying so rather than a 404; see handleAccountStats.
			api.Get(r, "/platforms/accounts/{id}/stats", s.handleAccountStats, readDenied)
			// The account's reusable YouTube streams, for the destination dialog's stream picker. It calls
			// YouTube, so a read token is denied; it never carries a stream key or ingest address.
			api.Get(r, "/platforms/accounts/{id}/youtube/streams", s.handleYouTubeStreams, readDenied)
			// The account's upcoming and active YouTube events, and the one click that turns an event's
			// auto-start on. Both call YouTube; neither carries a key.
			api.Get(r, "/platforms/accounts/{id}/youtube/events", s.handleYouTubeEvents, readDenied)
			// YouTube Studio's upcoming events for the schedule calendar, cached 15 minutes per account.
			api.Get(r, "/youtube/studio-events", s.handleYouTubeStudioEvents, readDenied)
			api.Post(r, "/platforms/accounts/{id}/youtube/events/{eventId}/auto-start", s.handleYouTubeEventAutoStart, readDenied)
			// Cross-platform analytics (Wave 4 #4): the live audience picture
			// and the per-stream reports. Reads of what the sampler stored --
			// none calls a platform -- and every one is denied to a read
			// token; see analytics.go and the readDenied flag.
			api.Get(r, "/analytics/live", s.handleAnalyticsLive, readDenied)
			api.Get(r, "/analytics/streams", s.handleAnalyticsStreams, readDenied)
			api.Get(r, "/analytics/streams/{id}", s.handleAnalyticsStream, readDenied)

			// Facebook's broadcast surface, scoped to a DESTINATION rather
			// than an account: one account can hold several broadcasts, and
			// the live video these act on is the one recorded against this
			// destination. See facebook_broadcast.go.
			//
			// The end is a POST because it is an irreversible outbound write,
			// which puts it behind requireCSRF with the rest of the
			// state-changing group. The health read answers 200 with
			// supported:false when there is nothing to report, exactly as the
			// stats route above does.
			api.Post(r, "/destinations/{id}/facebook/end-broadcast", s.handleEndFacebookBroadcast, readDenied)
			api.Get(r, "/destinations/{id}/facebook/stream-health", s.handleFacebookStreamHealth, readDenied)

			// Go-live metadata. The push is a job rather than a request so a
			// slow platform API cannot hold the dashboard open; the composer
			// polls the job for per-platform results. See metadata.go.
			r.Get("/metadata", s.handleMetadataOverview)
			r.Post("/metadata/push", s.handlePushMetadata)
			r.Get("/metadata/push/{id}", s.handleMetadataJob)
			// What is still editable on each account's current broadcast.
			// Fetched when the composer opens, never polled -- every row is a
			// live platform call.
			api.Get(r, "/metadata/broadcast-window", s.handleBroadcastWindow, readDenied)

			// Unified chat. Live messages arrive on the WebSocket, not here;
			// these four are the scrollback a freshly opened pane needs plus
			// the three things a socket cannot do. Deletion is addressed by
			// query parameters because a platform-issued message id does not
			// survive a path segment. See chat.go.
			api.Get(r, "/chat", s.handleChatOverview, readDenied)
			api.Get(r, "/chat/messages", s.handleChatMessages, readDenied)
			// Which connected chats are live, for the composer's chips. The
			// same reading POST /chat/send defaults to. No message content and
			// no credential: platform, account ref, and two booleans, like the
			// account list a read token already gets.
			r.Get("/chat/live", s.handleChatLive)
			// Finding one comment again. Searches the table rather than the
			// Hub's ring, which only holds this process's lifetime.
			api.Get(r, "/chat/search", s.handleChatSearch, readDenied)
			// The moderator's user card: what one person has said. Read from
			// our own scrollback, because no platform publishes this.
			api.Get(r, "/chat/users", s.handleChatUser, readDenied)
			// The operator's private notes and tags about a viewer. Personal data:
			// read-denied like the card itself, never published anywhere.
			api.Get(r, "/chat/users/notes", s.handleViewerNoteGet, readDenied)
			r.Put("/chat/users/notes", s.handleViewerNotePut)
			r.Delete("/chat/users/notes", s.handleViewerNoteDelete)
			// Automod's review list: what it flagged, for the Chat page's
			// Flagged chip (UX Council A48). Content, so read-scope denied.
			api.Get(r, "/chat/flags", s.handleChatFlags, readDenied)
			// Puts a message a rule held back on the overlays. Local and
			// reversible, so a POST like the local hide, not a delete.
			r.Post("/chat/flags/release", s.handleChatFlagRelease)
			r.Delete("/chat/messages", s.handleChatDeleteMessage)
			// Hiding is POST rather than DELETE because it is reversible, and
			// separate from delete because the two are different decisions:
			// one takes a message off the public feed, the other destroys it.
			r.Post("/chat/messages/hide", s.handleChatHideMessage)
			// Banning addresses a PERSON, not a message, so it is its own
			// route rather than a mode on the message ones.
			// Channel-wide rules act on the ROOM, not a message or a
			// person, so they get their own route too.
			api.Get(r, "/chat/settings", s.handleGetChatSettings, readDenied)
			r.Patch("/chat/settings", s.handleChatSettings)
			// X's muted viewers, and who moderates the chat: X's moderators
			// (by user id) and YouTube's liveChatModerators (by channel id,
			// the chat's channel owner only). One route set; the handlers
			// dispatch on the platform. Read-denied like the scrollback.
			api.Get(r, "/chat/mutes", s.handleChatMutes, readDenied)
			api.Get(r, "/chat/moderators", s.handleChatModerators, readDenied)
			r.Post("/chat/moderators", s.handleChatAddModerator)
			r.Delete("/chat/moderators", s.handleChatRemoveModerator)
			r.Post("/chat/bans", s.handleChatBan)
			r.Delete("/chat/bans", s.handleChatUnban)
			r.Post("/chat/send", s.handleChatSend)
			// Twitch's channel tools -- announcements, shoutouts, pins, Shield
			// Mode, warnings, blocked terms, chatters, AutoMod, roles, bans and
			// appeals -- are one resource path and the method picks the verb.
			// See chat_twitch_tools.go.
			api.Get(r, "/chat/twitch/{resource}", s.handleTwitchToolGet, readDenied)
			r.Post("/chat/twitch/{resource}", s.handleTwitchToolPost)
			r.Put("/chat/twitch/{resource}", s.handleTwitchToolPut)
			r.Patch("/chat/twitch/{resource}", s.handleTwitchToolPatch)
			r.Delete("/chat/twitch/{resource}", s.handleTwitchToolDelete)

			// Chat polls (#14). Results are counts with no voter in them, so
			// the GETs follow the method rule; starting and ending one posts
			// into every chat, so both are admin. See polls.go.
			r.Get("/polls", s.handleListPolls)
			r.Post("/polls", s.handleStartPoll)
			r.Get("/polls/export", s.handleExportPolls)
			r.Get("/polls/{id}", s.handleGetPoll)
			r.Post("/polls/{id}/end", s.handleEndPoll)

			// Viewer activity -- follows, subs, tips, raids (internal/activity).
			// Named activity, not alerts: that word is the operator's. The two
			// GETs name viewers and carry what they wrote, so a read token is
			// refused them as it is refused chat; the two POSTs reach the
			// overlay and are admin by the method rule. See activity.go.
			api.Get(r, "/activity", s.handleActivity, readDenied)
			api.Get(r, "/activity/sources", s.handleActivitySources, readDenied)
			r.Post("/activity/test", s.handleActivityTest)
			r.Post("/activity/{id}/replay", s.handleActivityReplay)
		})

		// A scraper has no CSRF token to double-submit, and this route is a
		// read-only GET, so requireCSRF is skipped. It is still authenticated;
		// handleMetrics says why.
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Use(s.requireScope)
			api.Get(r, "/metrics", s.handleMetrics, logSkip)
		})

		// OAuth redirects are top-level browser navigations, so they carry the
		// session cookie but cannot carry a CSRF header. The OAuth `state`
		// parameter is the CSRF defence for these two routes.
		//
		// Session-only, and this is the one place the method-shaped scope rule
		// in requireScope would have been wrong. Its premise is that GET does
		// not change anything, and GET /oauth/{platform}/callback does: it
		// stores a connected platform account. The `state` it demands is held
		// in the DATABASE rather than in a cookie, so a caller holding only a
		// bearer token could walk both halves of the flow and attach an account
		// to somebody else's server -- a write, reached by a credential this
		// release is otherwise promising is read-only.
		//
		// Requiring a session costs nothing real, because completing an OAuth
		// consent screen is something only a browser does, and a browser doing
		// it is signed in by definition.
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Use(s.requireSession)
			r.Get(routeOAuthStart, s.handleOAuthStart)
			r.Get(routeOAuthCallback, s.handleOAuthCallback)
		})

		// Kick's chat webhook. Outside requireAuth because Kick's servers post
		// here with no session and no header polyemesis issued; the
		// unguessable path segment is the whole credential, and the handler
		// compares it before doing anything else. See chat_wiring.go.
		r.HandleFunc(routeKickWebhook, s.handleKickChatWebhook)

		// X's chat webhook: the CRC GET and the event POST. Outside requireAuth
		// for the same reason, since X sends no session and no CSRF header. The
		// credential is the HMAC signature over the raw body, keyed by the X
		// client secret; failures are throttled per address. Two methods are
		// registered, not HandleFunc, so no other verb is routed. See
		// x_webhook.go.
		r.Get(routeXWebhook, s.handleXWebhookCRC)
		r.Post(routeXWebhook, s.handleXWebhookEvent)

		// The chat overlay's two reads. Outside every auth group because the
		// overlay key is not an API credential and requireAuth must never
		// learn to accept one; each handler resolves the key itself and
		// answers 401 for anything else. See overlays.go.
		r.Get("/overlay/config", s.handleOverlayConfig)
		r.Get("/overlay/events", s.handleOverlayEvents)

		// The WebSocket does its own auth; the browser cannot set headers on
		// the upgrade request, so CSRF middleware would reject it.
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			// A read-scoped token is welcome here, and stays welcome: watching a
			// stream go out is the monitoring use case scopes exist for.
			//
			// The reasoning that USED to stand here -- "the read pump discards
			// whatever the client sends, so this is telemetry out and nothing
			// in" -- was true and beside the point. It argued only about the
			// INBOUND direction, and the socket's problem was outbound: every
			// event was rendered by a bare json.Marshal with no principal
			// anywhere in the call, so a read token received the admin shape of
			// everything, including FFmpeg log lines carrying an argv.
			//
			// What makes the read scope safe here is now a thing rather than a
			// sentence: handleWS captures the principal at upgrade and every
			// frame goes through eventView over a CLOSED policy table, which
			// fails closed on an event type nobody has classified. See
			// ws_policy.go.
			r.Use(s.requireScope)
			r.Get("/ws", s.handleWS)
		})

		// Downloads are top-level navigations for the same reason.
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Use(s.requireScope)
			api.Get(r, "/recordings/{id}/download", s.handleDownloadRecording, readDenied)
			api.Get(r, "/recordings/stems/{name}/download", s.handleDownloadStem, readDenied)
			// A recording's chat, and any window of it. Viewer names, so
			// read-denied like /chat/messages. See chat_export.go.
			api.Get(r, "/recordings/{id}/chat", s.handleRecordingChat, readDenied)
			api.Get(r, "/chat/export", s.handleChatExport, readDenied)
			// Addressed by the JOB rather than by a filename: the export's
			// path was written by the server and is never handed to a client
			// to spell back at us.
			api.Get(r, "/clipper/jobs/{id}/download", s.handleDownloadClipExport, readDenied)
			api.Get(r, "/clips/{name}/download", s.handleDownloadClip, readDenied)
		})
	})

	// Preview playlist and segments. hls.js cannot attach headers, so this
	// relies on the session cookie, same-origin -- and now SAYS SO IN THE ROUTE
	// TABLE rather than only in this comment.
	//
	// Two things were wrong with the previous registration, and neither was
	// visible from the handler. It carried requireAuth but NOT requireScope,
	// making it the one authenticated group in the table with no scope check at
	// all -- so a read token reached it, and any request whose path ends
	// .m3u8 calls PreviewRequested, which starts the on-demand preview encoder
	// and keeps it alive for as long as the polling continues. And it was
	// registered with r.Handle, so it answered EVERY method, including the ones
	// the scope rule refuses everywhere else.
	//
	// Session-only closes the encoder-pinning for read AND admin bearers, at no
	// cost to the dashboard: the browser is the only thing that has ever
	// fetched these, and it has the cookie. GET and HEAD only, so the method
	// surface matches what a media element actually issues.
	r.Group(func(r chi.Router) {
		r.Use(s.requireAuth)
		r.Use(s.requireSession)
		// Source-qualified first; the bare path stays as an alias for the
		// default source so an existing player keeps working.
		// The grid's telemetry. Inside the session-only group with the preview
		// itself, since it describes the same thing.
		r.Get("/previews", s.handlePreviews)
		hlsSrc := s.hlsSourceHandler()
		top.Get(r, "/hls/{source:[0-9]+}/*", hlsSrc.ServeHTTP, logSkip)
		top.Head(r, "/hls/{source:[0-9]+}/*", hlsSrc.ServeHTTP, logSkip)
		hls := s.hlsHandler()
		top.Get(r, "/hls/*", hls.ServeHTTP, logSkip)
		top.Head(r, "/hls/*", hls.ServeHTTP, logSkip)
	})

	// --- the public origin ---
	//
	// Registered OUTSIDE every authenticated group, which is the whole point:
	// a viewer has no session and never will. requireAuth is deliberately
	// absent, and the guard is instead per-request inside the handlers, because
	// "is this stream public" is a setting an operator flips at runtime and a
	// route table is built once at startup. Both handlers refuse unless playout
	// is explicitly enabled; see the access rules at the top of playout.go.
	// The MCP server (#12). Outside /api/v1 because the path is what an MCP
	// client is configured with, and "/mcp" is what every guide tells people
	// to type. A bearer token only (requireToken), scope applied per tool by
	// the REST routes the tools dispatch to -- see mcp.go. POST only: the
	// transport is stateless, so there is no GET stream or DELETE to serve, and
	// chi answers those with 405 as the spec allows.
	//
	// root is THIS router: a tool's request is served on the same middleware
	// and routes as one from curl.
	root := http.Handler(r)
	r.Group(func(r chi.Router) {
		r.Use(s.requireAuth)
		r.Use(s.requireToken)
		r.Post(MCPPath, s.mcpEndpoint(root).ServeHTTP)
	})

	top.Handle(r, PlayoutPrefix+"*", s.playoutHandler(), logSkip)
	// The player page. It resolves to the same SPA bundle as the admin UI but
	// through its own route, so the frame-blocking headers can be relaxed for
	// an embed without relaxing them for the console.
	watch := s.watchHandler()
	r.Handle(WatchPath, watch)
	top.Handle(r, WatchPath+"/*", watch, secretInPath)
	// The chat overlay and its dock: the SPA, sessionless, GET only. Explicit
	// patterns rather than a wildcard, so the access log records the pattern.
	ovPage := s.overlayPageHandler()
	r.Get(OverlayPath, ovPage)
	r.Get(OverlayPath+"/dock", ovPage)
	// The path-key forms, for an OBS that drops the URL fragment. The handler
	// never reads {key}: the page does, from location.pathname, and sends it as
	// OverlayKeyHeader like the fragment form. Registered as patterns so the
	// access log records "/overlay/k/{key}" -- the key never reaches a log line
	// on a request that matched.
	r.Get(OverlayPath+OverlayKeyPath+"{key}", ovPage)
	r.Get(OverlayPath+"/dock"+OverlayKeyPath+"{key}", ovPage)
	// The poll widget (#14): the same overlay key, a separate OBS source so
	// it can be placed apart from the chat lines.
	r.Get(OverlayPath+"/poll", ovPage)
	r.Get(OverlayPath+"/poll"+OverlayKeyPath+"{key}", ovPage)
	// The alerts overlay: the same key again, a third OBS source for follows,
	// subs, tips and raids.
	r.Get(OverlayPath+"/alerts", ovPage)
	r.Get(OverlayPath+"/alerts"+OverlayKeyPath+"{key}", ovPage)

	if h, err := s.uiHandler(); err == nil {
		r.NotFound(h.ServeHTTP)
		notFound = h
	} else {
		s.log.Error("embedded UI unavailable", "err", err)
	}
}

// uiHandler is the NotFound terminal, resolved through a field so a test can
// mount the same closure over a populated `dist` and drive the SPA and asset
// branches THROUGH THE REAL MUX rather than beside it.
//
// That distinction is the whole of #167's residual. The branch table was driven
// against web.HandlerFor directly, with no requireAuth, no security headers and
// no request logger in front of it, while the mux this checkout and CI actually
// serve mounts a `dist` holding only .gitkeep -- so the configuration production
// ships was the one configuration no probe had ever entered end to end. A nil
// field is the shipped behaviour verbatim.
func (s *Server) uiHandler() (http.Handler, error) {
	if s.uiFS != nil {
		return web.HandlerFor(s.uiFS), nil
	}
	return web.Handler()
}

// UIBuilt reports whether a real UI is embedded, so main can warn on startup
// rather than letting the user discover a placeholder page.
func UIBuilt() bool { return web.Built() }

// ---------------------------------------------------------------- middleware

func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)

		// Routes flagged logSkip: health checks, metric scrapes, HLS and playout
		// segment reads would otherwise drown the log. The player beacon (every
		// open page, every fifteen seconds) is logSkipUnless5xx: its refusals are
		// counted on the scrape (polyemesis_playout_qoe_beacons_rejected_total),
		// and a WARN line per anonymous 4xx would let any stranger write the log.
		if p := s.currentPolicy(); p != nil {
			if rc := chi.RouteContext(r.Context()); rc != nil {
				pat := rc.RoutePattern()
				if p.pattern(pat, logSkip) || (p.pattern(pat, logSkipUnless5xx) && ww.Status() < 500) {
					return
				}
			}
		}
		level := slog.LevelDebug
		switch {
		case ww.Status() >= 500:
			level = slog.LevelError
		case expectedMCPRefusal(r, ww.Status()):
			// Debug, not WARN. See expectedMCPRefusal.
		case ww.Status() >= 400:
			level = slog.LevelWarn
		}
		s.log.Log(r.Context(), level, "http",
			"method", r.Method, "path", s.loggedPath(r),
			"status", ww.Status(), "dur", time.Since(start).Round(time.Millisecond))
	})
}

// expectedMCPRefusal reports whether a 4xx is the one an MCP client asks for
// on every connect: GET /mcp, answered 405.
//
// The streamable HTTP transport lets a client open a GET stream for messages
// the server starts, and the spec has a server that offers none answer 405.
// This one is stateless and never offers one, and every client tries anyway,
// so under the 4xx-is-WARN rule each assistant session wrote a warning about
// nothing into the operator's journal. Exactly this method, path and status:
// any other 405 is a client using the API wrongly, and any other answer on
// /mcp (a 401, a 403) is still worth a WARN.
func expectedMCPRefusal(r *http.Request, status int) bool {
	return status == http.StatusMethodNotAllowed && r.Method == http.MethodGet && r.URL.Path == MCPPath
}

// loggedPath is the path a request log line may carry: the ROUTE PATTERN it
// matched, not the path it arrived on.
//
// A path can be a credential. /api/v1/chat/kick/{secret} is how Kick's webhook
// proves it is Kick, and every 4xx or 5xx on it -- a GET instead of a POST, a
// body that is not JSON, a signature that does not verify -- is logged at WARN
// or ERROR, so the secret went into journald on exactly the requests that were
// not Kick's, contradicting SECURITY.md's promise that it is never logged.
// Logging the pattern redacts every path parameter by construction, so the
// next route with a secret in its path cannot repeat it.
//
// A request that matched no route, or only a wildcard, has no pattern that
// says anything, and there the raw path is logged: which unknown URL is being
// asked for is the one thing a 404 line is for.
// redactPathSecrets strips the two credentials a raw path can carry: an
// overlay key, and the playback token in /watch/<token> -- the form of the
// public player link an operator shares, and so the form most likely to be in
// a request. /watch/* is a wildcard route, which is why the raw path is logged
// at all.
func redactPathSecrets(p string) string {
	if strings.HasPrefix(p, WatchPath+"/") && len(p) > len(WatchPath)+1 {
		p = WatchPath + "/[redacted]"
	}
	return redactOverlayKeys(p)
}

func (s *Server) loggedPath(r *http.Request) string {
	rc := chi.RouteContext(r.Context())
	if rc == nil {
		return redactPathSecrets(r.URL.Path)
	}
	p := rc.RoutePattern()
	if s.currentPolicy().pattern(p, secretInPath) {
		// A wildcard that matched a credential: the pattern with the secret
		// segment redacted, never the path.
		return strings.TrimSuffix(p, "*") + "[redacted]"
	}
	if p == "" || strings.HasSuffix(p, "*") {
		// The raw path, minus any overlay key or playback token in it.
		return redactPathSecrets(r.URL.Path)
	}
	return p
}

// tokenRevoked reports whether an open socket's API token has been revoked.
//
// #706. THE STORE IS THE ONE SOURCE OF TRUTH, and it did not used to be.
//
// Revocation has two halves -- delete the row, and end any socket opened with
// it -- and the second half used to be an in-process map written by exactly one
// handler. handleRevokeAPIToken wrote it; handleChangePassword, which calls
// DeleteAllAPITokens, did not. So a password change removed every token from
// the database and left their sockets streaming admin-shaped events until the
// socket or the process died, while the response correctly reported zero
// surviving tokens.
//
// The revoke handler's own comment had predicted exactly this: "a second
// deletion path that did not do this would be a silent hole."
//
// Asking the store instead of a map makes every deletion path -- that handler,
// the password change, resetadmin (#718), and whatever is added next -- close
// the socket without being told to. That is the difference between a device and
// a convention: there is no second half left to forget.
//
// FAIL CLOSED on a read error, for the reason sessionEpochChanged below states:
// an unreachable store is not a reason to keep streaming to a client we can no
// longer check, and a store this socket cannot read is one requireAuth cannot
// read either.
//
// One indexed read per socket per ping period, the same cost as the session
// half beside it.
func (s *Server) tokenRevoked(id int64) bool {
	if s == nil || id == 0 {
		return false
	}
	exists, err := s.store.APITokenExists(id)
	if err != nil {
		s.log.Warn("cannot check whether an open socket's API token survives; closing it",
			"token", id, "err", err)
		return true
	}
	return !exists
}

func (s *Server) sessionEpochChanged(userID, was int64) bool {
	if s == nil || userID == 0 {
		return false
	}
	current, err := s.store.TokenEpoch(userID)
	if err != nil {
		s.log.Warn("cannot read the session epoch for an open socket; closing it",
			"user", userID, "err", err)
		return true
	}
	return current != was
}

// pingEvery is how often a socket pings, and therefore how long a revoked
// token's socket can survive. Tests shorten it; nothing else does.
func (s *Server) pingEvery() time.Duration {
	if s == nil {
		return pingPeriod
	}
	s.revokedMu.RLock()
	d := s.wsPingEvery
	s.revokedMu.RUnlock()
	if d > 0 {
		return d
	}
	return pingPeriod
}

// principal is who the current request is acting as. Both routes lead to the
// same single administrator; what differs is how the claim was made, which is
// what the CSRF and token-management rules key off.
type principal struct {
	// username is the signed-in account, empty for Bearer authentication.
	username string
	// token is set only for Bearer authentication.
	token *db.APIToken
	// userID and epoch describe a SESSION principal, and are both zero for
	// Bearer authentication.
	//
	// They are carried here rather than re-read where they are needed because
	// re-reading them means calling s.authenticate again, and
	// TestOnlyTwoFunctionsAuthenticate exists to keep the number of places that
	// resolve a principal at two. The one consumer is handleWS, which needs to
	// ask, on a socket that is already open, whether the epoch this session was
	// signed against is still current -- see the note there (#159).
	userID int64
	epoch  int64
}

type ctxKey int

const principalKey ctxKey = iota

func principalFrom(ctx context.Context) (*principal, bool) {
	p, ok := ctx.Value(principalKey).(*principal)
	return p, ok
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "not signed in")
			return
		}
		// A cookie session gets its CSRF cookie re-sent whenever the one the
		// browser holds is not the value bound to the session: one minted
		// before the binding (every browser signed in across that upgrade), or
		// one somebody planted. Before requireCSRF, so even a write refused for
		// a stale cookie carries the fix and the SPA's next attempt succeeds.
		if p.token == nil {
			s.sessions.RefreshCSRFCookie(w, r)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	})
}

// authenticate resolves a Bearer token or a session cookie, in that order: a
// client that bothered to send a token meant to use it, and silently falling
// back to an ambient cookie would make a revoked token look like it still
// works.
func (s *Server) authenticate(r *http.Request) (*principal, error) {
	if raw := auth.BearerToken(r); raw != "" {
		tok, err := s.store.LookupAPIToken(raw)
		if err != nil {
			return nil, auth.ErrUnauthorized
		}
		// AN MCP TOKEN IS A CREDENTIAL FOR /mcp AND NOWHERE ELSE. On any other
		// route it is exactly as good as no token -- the same 401 an unknown
		// one gets -- so an assistant's token cannot be replayed against the
		// REST API, the WebSocket or the events stream.
		//
		// The one exception is a request the MCP endpoint itself built to run
		// a tool (mcpDispatch). It carries mcpCallKey in its context, which no
		// client can set: context values do not cross the network. That
		// request acts with the token's BASE tier, and this is the only place
		// the base tier is applied -- every scope check downstream compares
		// against db.ScopeAdmin and sees an ordinary read or admin token.
		if db.IsMCPScope(tok.Scope) {
			if _, dispatched := mcpCallFrom(r.Context()); dispatched {
				base := *tok
				base.Scope = db.BaseScope(tok.Scope)
				return &principal{token: &base}, nil
			}
			if r.URL.Path != MCPPath {
				return nil, auth.ErrUnauthorized
			}
		}
		return &principal{token: tok}, nil
	}
	claims, err := s.sessions.FromRequest(r)
	if err != nil {
		return nil, err
	}
	// Subject is the user id, written by Issue. A token that got this far has a
	// valid signature and has already passed checkEpoch, so a subject that will
	// not parse is not a credential problem -- it is a token this build did not
	// mint. Zero then.
	//
	// A zero here makes the socket check in handleWS fail OPEN, not closed:
	// both `sessionUser != 0` there and `if userID == 0 { return false }` in
	// sessionEpochChanged skip the re-check, so such a socket would never be
	// closed by a password change. That is unreachable in this build --
	// auth.Manager.checkEpoch refuses an unparseable
	// subject before authenticate returns, pinned by
	// TestATokenWithAnUnparseableSubjectIsRefused -- and it is written down
	// this way round because the previous wording claimed the opposite. A
	// comment that says "fails closed" over code that fails open is worth less
	// than no comment: it is the thing a reader trusts instead of checking, and
	// this PR closed five defects of exactly that shape.
	//
	// If checkEpoch ever stops guarding this, the fix belongs there or in an
	// explicit refusal here -- not in restoring the sentence.
	userID, _ := strconv.ParseInt(claims.Subject, 10, 64)
	return &principal{username: claims.Username, userID: userID, epoch: claims.Epoch}, nil
}

// What a read-scoped token may reach is declared on each route's registration
// with the readWrite and readDenied flags, and the obs scope's single route with
// obsScope; see route_policy.go for the reasoning behind each.

// requireScope enforces what a token is ALLOWED to do, once requireAuth has
// settled who it is. It must run after requireAuth, which is what puts the
// principal in the context.
//
// The rule is shaped by METHOD, not by a table of routes: a read-scoped token
// gets GET and HEAD plus the short allowlist above, and everything else is 403.
// The alternative considered and rejected was classifying every route in the
// API as monitor/admin/session, which is a large diff whose real cost is
// permanent -- every route added afterwards has to be classified correctly by
// whoever adds it, and a route someone forgets to classify would default to
// reachable. Here a route added tomorrow is denied to read tokens by
// construction, with no list to remember to update.
//
// Session principals pass untouched. Scopes describe a token; the operator
// signed in at the console is not one, and the session-only group is a
// different question asked in a different place.
func (s *Server) requireScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.gateScope(next, w, r)
	})
}

// gateScope is requireScope's per-request decision. It is a method rather than
// part of the closure so the branches are read as one function.
func (s *Server) gateScope(next http.Handler, w http.ResponseWriter, r *http.Request) {
	p, ok := principalFrom(r.Context())
	// NO PRINCIPAL IS A REFUSAL, not a pass. #710.
	//
	// requireSession and requireCSRF both fail closed on !ok; this one
	// passed, which made "mounted without requireAuth, or after it in the
	// wrong order" a silent loss of scope enforcement rather than a 401.
	// Every group carrying this today also carries requireAuth, so this
	// changes no live behaviour -- it removes the affordance.
	//
	// The p.token == nil arm below is a DIFFERENT case and is deliberate:
	// a session principal is not a scoped token, which is what the comment
	// above requireScope says.
	if !ok {
		writeError(w, http.StatusUnauthorized, "not signed in")
		return
	}
	if p.token == nil || p.token.Scope == db.ScopeAdmin {
		next.ServeHTTP(w, r)
		return
	}
	// THE OBS SCOPE IS DECIDED HERE AND NEVER FALLS THROUGH. Below this
	// branch every non-admin scope is read, and read reaches every GET;
	// an obs token must not, so it gets its own allowlist of one and a
	// refusal for everything else, reads included.
	if p.token.Scope == db.ScopeOBS {
		if s.obsRouteAllowed(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusForbidden,
			"this API token has the \"obs\" scope, which reaches POST /api/v1/obs/events and nothing else")
		return
	}
	// Anything that is not admin is treated as read-only, including a
	// scope string this build does not recognise. A value that arrived
	// from a newer schema or a hand-edited row should narrow what a
	// credential can do, never widen it.
	//
	// The denials are checked BEFORE the method, because their whole point
	// is that the method is the wrong question for them.
	if s.routeMatches(r, func(pattern string) bool { return s.currentPolicy().pattern(pattern, readDenied) }) {
		writeError(w, http.StatusForbidden,
			"this API token is read-only; this endpoint returns a credential or "+
				"does real work, so it needs a token with the \"admin\" scope")
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		next.ServeHTTP(w, r)
		return
	}
	if s.routeMatches(r, func(pattern string) bool { return s.currentPolicy().pattern(pattern, readWrite) }) {
		next.ServeHTTP(w, r)
		return
	}
	writeError(w, http.StatusForbidden,
		"this API token is read-only; mint a token with the \"admin\" scope to make changes")
}

// obsRouteAllowed reports whether the request's route is on the obs allowlist.
func (s *Server) obsRouteAllowed(r *http.Request) bool {
	return s.routeMatches(r, func(pattern string) bool {
		return s.currentPolicy().route(r.Method, pattern, obsScope)
	})
}

// routeMatches asks match about the request's matched route pattern. A request
// with no route context matches nothing, and match is not called.
func (s *Server) routeMatches(r *http.Request, match func(pattern string) bool) bool {
	rc := chi.RouteContext(r.Context())
	return rc != nil && match(rc.RoutePattern())
}

func (s *Server) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// CSRF exists because the browser attaches the session cookie on its
		// own. Nothing attaches an Authorization header on its own, so a
		// token-authenticated request is not forgeable cross-site and the
		// double-submit token has nothing left to protect.
		if p, ok := principalFrom(r.Context()); ok && p.token != nil {
			next.ServeHTTP(w, r)
			return
		}
		if err := s.sessions.CheckCSRF(r); err != nil {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ------------------------------------------------------------------ helpers

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if v == nil {
		w.WriteHeader(status)
		return
	}
	// ENCODE FIRST, THEN COMMIT THE STATUS. This used to write the status line
	// and then encode straight onto the wire, discarding the error -- so a value
	// encoding/json refuses (a NaN from a loudness meter reading digital
	// silence was the one that happened) went out as "200" with an empty body,
	// which a client can parse as neither the payload nor an error, and nobody
	// was told. json.Encoder buffers the whole value before writing anyway, so
	// encoding into a buffer here costs nothing extra and leaves the status
	// still ours to choose when the encode fails.
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		slog.Error("a response body could not be encoded; answering 500 instead of an empty success",
			"status", status, "type", fmt.Sprintf("%T", v), "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(apiError{Error: "the response could not be encoded; this is a server bug and has been logged"})
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// apiError is the single error shape the SPA handles.
//
// Code is the MACHINE-READABLE half, and it exists because the alternative was
// the UI matching on the English sentence. A dashboard that has to tell "this
// install has no programme yet" from "the reconcile failed" by reading
// body.error breaks the day the sentence is reworded, and breaks silently in
// every locale that translates it. Absent on every error that has nothing to
// say beyond its status, which is why it is omitempty: adding a code is a
// deliberate act, one per condition a client is expected to BRANCH on.
type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

// writeErrorCode is writeError with the branch key set.
func writeErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apiError{Error: msg, Code: code})
}

// codeNoSource is the one code this change introduces: there is no programme on
// this install, so the thing being asked for does not exist to be acted on.
//
// ui/src/lib/api.ts carries it onto ApiError.code so a caller can branch
// without reading the sentence.
// codeSourceRequired is a create body that did not say which programme the
// thing being created belongs to.
//
// DISTINCT FROM codeNoSource, and the difference matters to the operator.
// no_source means the install has no programme at all and nothing they type
// will help. source_required means there are several and they have to pick one:
// the request was well formed, the choice was simply not made.
const codeSourceRequired = "source_required"

const codeNoSource = "no_source"

// codeSettingsConflict: the settings document was saved by somebody else after
// this client read it, so its save was refused rather than reverting theirs.
// The console branches on it to offer a reload instead of a retry, since a
// retry would conflict again. See handlePutSettings.
const codeSettingsConflict = "settings_conflict"

// noSourceMsg is the sentence, written once so that twenty routes cannot drift
// into twenty wordings of it.
//
// It names the SCREEN, not the concept. An operator meeting this has usually
// just installed the product, and "create a source" is a phrase they have no
// reason to recognise yet -- the Sources page is the thing they can go and
// look at.
const noSourceMsg = "this install has no source yet, so there is no programme to act on. " +
	"Create one on the Sources page first."

// errNoSource is the same refusal as an ERROR, for the helpers that are shared
// by several routes and are in no position to write a response themselves.
//
// Its callers must map it back onto writeNoSource rather than rendering it with
// whatever status they use for their own failures: destinationBaseArgv's other
// errors are 409s about a destination that cannot be built, and answering 409
// here would tell an operator their destination is broken when what is missing
// is the whole programme.
var errNoSource = errors.New(noSourceMsg)

// writeNoSource is the refusal itself. 503, because the condition is temporary
// and the operator is the one who ends it.
func writeNoSource(w http.ResponseWriter) {
	writeErrorCode(w, http.StatusServiceUnavailable, codeNoSource, noSourceMsg)
}

// writeNoSourceStored is the same refusal from PUT /settings, which answers it
// AFTER storing the rest of the document and so has to hand back the version
// it stored -- see failStored in handlePutSettings. A named helper rather than
// an inline body so TestEveryNoSourceRefusalIsAGuardOrIsRecorded still finds
// the site by name.
func writeNoSourceStored(w http.ResponseWriter, version string) {
	writeJSON(w, http.StatusServiceUnavailable, storedSettingsError{
		apiError: apiError{Error: noSourceMsg, Code: codeNoSource},
		Version:  version,
	})
}

// requireSource refuses a request that needs a running programme when there is
// none.
//
// AT THE ROUTER, not in each handler, and that is the whole design. The
// alternative -- a nil check at the top of every handler that dereferences the
// engine -- is a rule enforced by whoever remembers it, which is how
// /destinations/{id}/expert came to read Engine.Tools through a nil-check on
// the RESULT rather than on the receiver. Membership of the r.With() list at
// the registration site is the statement, so a route added without one is a
// route somebody has to have thought about.
//
// IT HANDS THE ENGINE IT RESOLVED TO THE HANDLER. The last source may be
// deleted (db.DeleteSource), and Manager.reconcile then deletes from the engine
// map, so a handler that re-read the set after this check could find nothing
// where the check found a programme. The engine read here travels in the
// request context and scopedEngine returns it for a request that names no
// programme, so the check and the use are one read. A request that names one
// (?source=) resolves that engine and still refuses with 409 if it has gone.
//
// It is deliberately NOT applied to the routes an operator recovers through --
// /setup, /auth/*, /sources*, /settings, /status, /system, /stats, /levels,
// /ws, /metrics -- nor to the ones over files that outlive a programme:
// /library*, /recordings*, /clipper* and the FILE side of /clips -- the
// listing, the download and the delete. Those answer for an install with no
// source, which is a different sentence from answering as if it had one. Only
// the two routes that act on the rolling buffer itself are guarded; a delete
// that an operator can see the target of and never perform is a disk that
// only fills.
func (s *Server) requireSource(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e := s.engOrNil()
		if e == nil {
			writeNoSource(w)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), resolvedEngineKey{}, e)))
	})
}

// resolvedEngineKey carries the engine requireSource resolved.
type resolvedEngineKey struct{}

// resolvedEngine is the engine requireSource handed down, or nil on a route
// that carries no guard.
func resolvedEngine(r *http.Request) *engine.Engine {
	e, _ := r.Context().Value(resolvedEngineKey{}).(*engine.Engine)
	return e
}

// writeCreateError renders a create failure, lifting "there is no source" out
// of the 400 the rest of them share.
//
// db.CreateDestination and db.CreateRendition resolve an omitted source_id
// through DefaultSourceID, which answers db.ErrSourceNotFound on an install
// with none. That is not a malformed request -- the body was fine and the
// operator can do nothing to it that would help -- so it is the one create
// failure that is not the client's fault.
func writeCreateError(w http.ResponseWriter, err error) {
	if errors.Is(err, db.ErrSourceNotFound) {
		writeNoSource(w)
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// writeNoSuchEndpoint answers exactly as an unrouted /api path does.
//
// The bytes are duplicated from internal/web's API-miss branch rather than
// imported, because they are a WIRE CONTRACT between two packages that must not
// depend on each other: web is the embedded SPA and knows nothing about the
// route table, and api must not reach into the UI bundle to write a 404. The
// duplication is held honest by a test that drives BOTH through the real router
// and compares them byte for byte, so the copies cannot drift silently -- see
// TestWrongKickSecretIsIndistinguishableFromAnUnroutedPath.
//
// It exists for the one handler whose ROUTE IS ITS SECRET: a wrong secret on
// /api/v1/chat/kick/{secret} has to be indistinguishable from a path that is
// not mounted, and http.NotFound's text/plain body was not (#158).
func writeNoSuchEndpoint(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"error":"no such endpoint"}` + "\n"))
}

// writeStoreError maps store errors onto sensible statuses so handlers do not
// each reinvent the mapping.
func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	// A DUPLICATE NAME IS A CONFLICT, NOT A MALFORMED REQUEST. The body was
	// perfectly well formed; what it asked for collides with something that
	// already exists, and 409 is the answer that says so -- a client can offer
	// "rename the other one" for a conflict and cannot for a 400.
	//
	// Both alert rules and hooks reach here, which is why the mapping is at
	// this one point rather than in each handler: the next writer that grows a
	// name check inherits it instead of being remembered.
	case errors.Is(err, alerts.ErrDuplicateRuleName), errors.Is(err, hooks.ErrDuplicateHookName):
		writeError(w, http.StatusConflict, err.Error())
	// A 404 ABOUT THE ROW, and it is deliberately NOT the install-wide refusal.
	//
	// db.ErrSourceNotFound serves two meanings -- "no row with this id", from
	// every single-row getter, and "this install has no source at all", from
	// DefaultSourceID -- and this mapping cannot tell them apart. It was the
	// 503 briefly, which meant a lookup that failed for ONE id reported that
	// the whole install had no source: PUT /source/annotations resolves the
	// default engine's row through GetSource, so an install with four sources
	// whose default row had gone would answer "this install has no source yet,
	// create one on the Sources page" while the Sources page listed four. The
	// UI branches on that code, correctly, and would have drawn the
	// fresh-install empty state over a populated install.
	//
	// The install-wide meaning arrives at the HTTP surface from exactly two
	// places, both creates, both through writeCreateError, which lifts it
	// there and only there. Everything reaching this function resolved a row by
	// id, so the row is what the answer is about. This also puts the mapping
	// back in agreement with sources.go's own sourceStatus(), which has always
	// answered 404 for this sentinel.
	case errors.Is(err, db.ErrSourceNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, db.ErrNoUser):
		writeError(w, http.StatusConflict, "setup has not been completed")
	// A START REFUSED BECAUSE THE PLATFORM SHUT DOWN (Trovo, 30 June 2026).
	// The row is fine and the request well formed; what it asks for conflicts
	// with the world, and the sentence naming the shutdown is the whole answer.
	// Without this case it fell through to 500, which reads as a server fault.
	case errors.Is(err, db.ErrPlatformRetired):
		writeError(w, http.StatusConflict, err.Error())
	// A START REFUSED BECAUSE CAPTIONS GO TO YOUTUBE BY HTTP POST AND NO CAPTION
	// INGESTION URL IS STORED FOR THE CURRENT KEY (#8). Same shape: the request is
	// fine, the world is not ready, and the sentence names the button.
	case errors.Is(err, db.ErrCaptionIngestMissing):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrStateConflict):
		// The sentence is passed through rather than replaced, because unlike
		// the two cases above this one is per-request: WHICH state blocked the
		// operation is the whole of what the operator needs to know, and it is
		// the store that knows it.
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// badRequestError carries a 400 OUT of a db.UpdateSettings closure, so the
// response is written after the store's settings lock has been released.
//
// The obvious shape -- call writeError inside the closure and tell the handler
// the response is already written -- puts a socket write inside that lock, and
// a client that stops reading its response can then hold it. That is the same
// hazard readJSONBody exists to remove, arriving from the other direction, and
// it would sit in the handler whose comments claim the network is kept out.
//
// So nothing inside a settings closure touches the ResponseWriter. It returns
// this, the handler matches it with errors.As once UpdateSettings has returned,
// and the message reaches the client unchanged.
type badRequestError struct{ msg string }

func (e badRequestError) Error() string { return e.msg }

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, ok := readJSONBody(w, r)
	if !ok {
		return false
	}
	if err := decodeJSONInto(body, v); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// readJSONBody buffers the request body, so that a caller holding a lock can
// take the NETWORK out of the locked span.
//
// The two settings handlers need this. They decode over the STORED document --
// that is what makes a partial payload safe -- so the decode has to happen
// inside db.UpdateSettings, which holds the store's settings mutex. Reading the
// body there would hold that mutex for as long as the body took to arrive, and
// the body arrives at the speed of the operator's network. ReadHeaderTimeout
// bounds the headers only (cmd/polyemesis/main.go), so a save from a phone on a
// dying connection would stall every other settings writer in the install --
// including the scheduler's sweep, which is not a request that can be retried
// by a human who noticed.
//
// 1 MB is far more than any polyemesis payload; the cap stops a malformed or
// malicious body from being buffered wholesale. Exceeding it fails here rather
// than at Decode, with the same status and the same message text.
func readJSONBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return nil, false
	}
	return body, true
}

// decodeJSONInto is decodeJSON's second half, over bytes already read. It
// returns badRequestError rather than writing, so a settings closure can use it
// without touching the ResponseWriter under the store's lock.
//
// A sent array or map REPLACES the one already in v rather than merging into it
// by index or key; see resetSentCollections. On a freshly zeroed v that is a
// no-op, so it matters only to the handlers that decode over a stored row.
func decodeJSONInto(body []byte, v any) error {
	resetSentCollections(body, v)
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequestError{"invalid request body: " + err.Error()}
	}
	return nil
}

func idParam(r *http.Request, name string) (int64, error) {
	return strconv.ParseInt(chi.URLParam(r, name), 10, 64)
}
