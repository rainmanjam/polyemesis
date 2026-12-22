package engine

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rainmanjam/polyemesis/internal/alerts"
	"github.com/rainmanjam/polyemesis/internal/authgate"
	"github.com/rainmanjam/polyemesis/internal/config"
	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/events"
	"github.com/rainmanjam/polyemesis/internal/eventstream"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/hooks"
	"github.com/rainmanjam/polyemesis/internal/recording"
	"github.com/rainmanjam/polyemesis/internal/relay"
	"github.com/rainmanjam/polyemesis/internal/rtmpserver"
	"github.com/rainmanjam/polyemesis/internal/scheduler"
	"github.com/rainmanjam/polyemesis/internal/srtla"
	"github.com/rainmanjam/polyemesis/internal/srtserver"
	"github.com/rainmanjam/polyemesis/internal/stats"
	"github.com/rainmanjam/polyemesis/internal/transcribe"
)

// Manager runs one Engine per source.
//
// The alternative was to make a single Engine internally multi-source, which
// would have meant reworking the hub, the reconciler, the destination and
// rendition maps, the silence tier and the failover selector all at once --
// every one of which is already correct for exactly one programme. Running N
// engines reuses all of that as-is, and the only genuinely shared state is the
// relay port allocator.
//
// That allocator is the reason this type has to exist rather than main.go
// keeping a slice: two engines minting their own allocators over the same base
// and span would hand out identical relay ports, and the second programme's
// destinations would quietly bind onto the first programme's traffic. One
// allocator, handed to every engine.
type Manager struct {
	// drains is the install-wide record of which engine has which destination
	// draining its broadcast delay, shared by every engine this builds. See
	// drainRegistry.
	drains *drainRegistry

	log   *slog.Logger
	cfg   config.Config
	store *db.DB
	tools *ffmpeg.Tools
	bus   *events.Broker
	alloc *relay.PortAllocator

	// host is the one resource sampler for this process, and recman is the one
	// read-only view of the recordings directory. Both are INSTALL-WIDE state
	// that used to be reached through whichever engine happened to be default,
	// which made the answer depend on a programme running — and on WHICH one.
	// Neither is guarded by mu: both are set once in NewManager and are
	// internally synchronised.
	host   *stats.Host
	recman *recording.Manager
	// ONE runner for the whole install, not one per engine.
	//
	// `schedules` has no source_id (schema.sql) -- a timetable is a property of
	// the box, not of a programme. Running a Runner per engine put N of them on
	// one table: whichever swept first wrote `enabled` on EVERY destination
	// including other programmes', reconciled only ITS OWN engine, and marked
	// the occurrence handled. The others then read it as handled and never
	// reconciled, so those destinations were enabled in the database with no
	// process publishing -- a scheduled broadcast that did not go on air while
	// the log said `schedule fired`. MarkScheduleRun's `WHERE last_run_at < ?`
	// is a ratchet on the row, not a lease over the work, and the Actuator
	// cannot see whether it won it.
	//
	// One runner makes that unrepresentable rather than merely unlikely, and
	// its Reconcile is Manager.Reconcile, which covers every engine. See #526.
	sched *scheduler.Runner
	// startPrep runs before a SCHEDULED start writes a destination's enable
	// flag. See SetStartPrep.
	startPrep atomic.Pointer[func(ids []int64) func()]
	// hostStop ends the sampler goroutine. Set by Start, called by Stop.
	hostStop context.CancelFunc

	// syncMu serialises Sync and reconcileSharedIngest end to end, the way
	// Engine.reconcileMu does for a single engine's Reconcile.
	//
	// It is NOT mu. mu guards the fields and is dropped in the middle of both
	// functions on purpose, because building an engine or binding a listener
	// takes far too long to hold a lock the status endpoints need. That gap is
	// the bug: Manager.Reconcile is reached from several HTTP handlers, so two
	// passes could both observe a source with no engine, both build and Start
	// one, and both write m.engines[id]. The second overwrote the first, and
	// the loser stayed RUNNING -- hub, ingest child and relay ports -- with
	// nothing holding a reference that could stop it. reconcileSharedIngest has
	// the same shape around the listener sockets.
	//
	// Always taken OUTSIDE mu. Nothing may acquire it while holding mu.
	syncMu sync.Mutex

	// settingsMu serialises a settings SAVE end to end: the write into
	// m.settings and the push of the resulting snapshot into the engines are
	// one indivisible step, and so is the pair "an engine becomes visible / an
	// engine is handed the settings" in Sync's creation path.
	//
	// It exists because of what engineSettings changed. A SetX used to push
	// only its own value -- SetHooks called eng.SetHooks and touched nothing
	// else -- so two setters running at once could not interfere. Every SetX
	// now pushes the WHOLE snapshot, which is what makes a forgotten setting
	// unrepresentable, and which turns any gap between a setter's write and its
	// push into a lost update:
	//
	//	SetHooks:     write hooks=d ......................... push {d, nil}
	//	SetLifecycle:      write lifecycle=o ... push {d, o}
	//
	// SetHooks read the block before SetLifecycle's write landed and pushed it
	// afterwards, rolling the engine's observer back to nil. Nothing corrects
	// it: m.settings still says o, so the manager does not disagree with itself
	// and no later push is triggered. That is the SAME invisible failure
	// engineSettings exists to prevent -- a coordinator the operator wired, the
	// manager agrees is wired, and that programme's YouTube broadcasts sitting
	// in "testing" for the whole show -- in a new place. #741.
	//
	// It is NOT mu, for the reason syncMu is not mu: the push calls eng.SetX,
	// which takes each ENGINE's lock, and holding mu across that would order
	// the manager's lock above every engine's. It is not syncMu either, because
	// Sync holds that across every engine's Start and a settings save must not
	// wait on ffmpeg.
	//
	// Always taken OUTSIDE mu. Nothing may acquire it while holding mu.
	settingsMu sync.Mutex

	mu sync.RWMutex
	// srt and rtmp are the one-port listeners, one per protocol, each shared by
	// every source. Nil when the port could not be bound, which is logged
	// rather than fatal: one protocol failing to bind must not take the other
	// -- or the engines -- down with it.
	//
	// Two slots rather than one because they are two sockets with two different
	// jobs on the far side: srtserver delivers into an engine's hub, rtmpserver
	// re-publishes to a subscriber the engine spawns. What they share is the
	// bookkeeping, which is why reconcileListener is written once.
	srt      *srtserver.Server
	srtAddr  string
	rtmp     *rtmpserver.Server
	rtmpAddr string
	// srtla is the bonding receiver (#6) in front of srt, nil while its port
	// is 0 or the SRT listener is down -- it has nowhere to deliver without it.
	srtla         *srtla.Server
	srtlaAddr     string
	srtlaUpstream string
	engines       map[int64]*Engine
	order         []int64 // source ids in display order, so Default is deterministic
	// retiredAlerts and retiring keep a deleted programme's alert delivery
	// counts in the install's totals. See RetiredAlertStats. Under mu.
	retiredAlerts alerts.Stats
	retiring      map[*alerts.Notifier]struct{}
	// stopping holds engines taken out of engines (or never put in, for a
	// failed start) that are being stopped, so RecorderRunning still sees a
	// recorder finalising its last segment. The value is whether the engine's
	// Stop has returned; even then an entry stays until the engine itself
	// reports no recorder, because a stop a concurrent reconcile began is not
	// one Engine.Stop waits for. Under mu.
	stopping map[*Engine]bool
	ctx      context.Context // NOSONAR godre:S8242: the ctx main passes to Start, cancelled at process shutdown; Reconcile starts engines under it later, so they outlive the call that starts them
	started  bool
	// stopped is set by StopWithin and cleared by Start, under mu. It is not
	// !started: a Manager that was never started still binds on Reconcile, as
	// it always has; one that has been STOPPED must not, because a reconcile
	// arriving late -- a job finishing during shutdown -- would re-bind the
	// shared listeners StopWithin just closed. See reconcileSharedIngest.
	stopped bool

	// settings is every Manager-level setting that has to reach an engine.
	//
	// Guarded by mu for every access, and by settingsMu for the whole save.
	// The ONLY write is the one saveEngineSetting makes; the only reads are the
	// one it takes under that same write lock and engineSettingsSnapshot.
	// Because nothing else touches the block, no caller can write one field and
	// then push a snapshot that another caller's write has already moved past.
	settings engineSettings
}

// engineSettings is THE list of install-wide settings an engine is handed after
// it is built, and the reason it is one struct rather than four loose fields on
// Manager.
//
// Every one of these is remembered rather than applied once, because engines
// are created and destroyed as an operator adds and removes sources long after
// main wired the process up. A value pushed only into the engines that happened
// to be running at wiring time is silently lost the moment a source is added,
// and each of these has its own flavour of that failure: a programme whose
// recordings never transcribe, one whose hooks never fire, one that chases a
// dead webhook for a different number of tries than every other source, and --
// the worst of them -- one whose YouTube destinations stream perfectly while
// their broadcasts sit in "testing" for the whole show. All four are invisible.
// Nobody reports them; they report the symptom, days later.
//
// THE MISTAKE THIS STRUCT PREVENTS is the one that survived the first fix.
// Remembering the values got each setting a Manager field and a SetX method
// that looped over the live engines, and a second, hand-written block in Sync's
// creation path that re-applied them to a new engine. Two lists that had to
// agree, kept in step by nothing but a comment. Add a fifth setting, wire the
// SetX loop, forget the block, and the setting works on every engine until the
// operator adds a source -- at which point it works on all of them except the
// new one, with no error anywhere. Adding a field here and a line to
// applyEngineSettings now reaches both paths by construction, because there is
// only one path.
type engineSettings struct {
	tw            *transcribe.Tools
	modelsDir     string
	nice          func(name string, args []string) (string, []string)
	alertAttempts int
	hooks         *hooks.Dispatcher
	stream        *eventstream.Hub
	lifecycle     LifecycleObserver
	keyChecker    KeyChecker
	accountHealth AccountHealthReader
	platHealth    PlatformHealthChecker
	// alertGate is not a setting anybody saves: NewManager builds it once.
	// It rides here anyway because this is the one path every engine is
	// configured through, and an engine that missed it would publish its own
	// copy of every disk.low -- the duplicate the gate exists to remove.
	alertGate *alerts.InstallGate
	// facebookCaptions is the startup environment's caption switch, like
	// alertGate not something anybody saves.
	facebookCaptions bool
	// ingestLoss is the stop-on-ingest-loss handler the API installs.
	ingestLoss IngestLossHandler
}

// engineSettingsSnapshot reads the settings block WHOLE, in one acquisition of
// mu. Every push starts from a value of this shape: either one returned here,
// or the copy saveEngineSetting takes under the write lock it is already
// holding, which is the only other read of the block.
//
// A push that read m.settings field by field, or once per engine, would be a
// push of a state that never existed -- half of one save and half of the next,
// and different halves for different engines. One read of the whole struct
// under one lock makes that unrepresentable rather than unlikely.
func (m *Manager) engineSettingsSnapshot() engineSettings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.settings
}

// applyEngineSettings pushes ONE snapshot of the install-wide settings into one
// engine. It is called from Sync's creation path, so an engine born after
// wiring gets the same settings as its siblings, and from applyEngineSettingsAll
// on every save, so a setting saved later reaches the engines already running.
//
// The snapshot is an ARGUMENT rather than something this function reads, which
// is the difference between the two shapes of #741. Reading it here meant the
// value each engine got was whatever the block held at the moment that engine's
// turn came round, so a save landing mid-loop gave the first engines one state
// and the rest another, and a stale caller could push a state older than the
// one already applied. Taking it from the caller means the caller decides -- and
// the caller holds settingsMu while it does.
//
// Applied unconditionally, zero values and all. That is deliberate: a guard at
// this call site is a fifth thing to keep in step, and every setter downstream
// already treats its zero as "not configured" -- Engine.SetTranscriber
// substitutes the install's models directory for an empty one and a nil
// *transcribe.Tools is simply an install without whisper.cpp,
// alerts.Notifier.SetRetry ignores a non-positive budget and a nil receiver,
// and a nil dispatcher or observer is what an unconfigured engine already
// holds. The push runs OUTSIDE m.mu because eng.SetX takes the ENGINE's lock
// and holding m.mu across that would put the manager's lock above every
// engine's.
func (m *Manager) applyEngineSettings(eng *Engine, s engineSettings) {
	eng.SetTranscriber(s.tw, s.modelsDir, s.nice)
	eng.SetAlertRetry(s.alertAttempts)
	eng.SetHooks(s.hooks)
	eng.SetStream(s.stream)
	eng.SetLifecycle(s.lifecycle)
	eng.SetKeyChecker(s.keyChecker)
	eng.SetAccountHealth(s.accountHealth)
	eng.SetPlatformHealth(s.platHealth)
	eng.SetAlertGate(s.alertGate)
	eng.SetFacebookCaptions(s.facebookCaptions)
	eng.SetIngestLossHandler(s.ingestLoss)
}

// applyEngineSettingsAll is the other half: every save ends here rather than
// writing its own loop, so the set of settings a running engine receives cannot
// drift from the set a new one receives. One snapshot reaches every engine.
//
// Callers must hold settingsMu. Without it two saves interleave and the slower
// one's older snapshot lands last; see settingsMu.
func (m *Manager) applyEngineSettingsAll(s engineSettings) {
	for _, eng := range m.Engines() {
		m.applyEngineSettings(eng, s)
	}
}

// saveEngineSetting is the WHOLE of every Manager SetX: mutate the block, then
// push what the mutation produced, with settingsMu held across both.
//
// The mutation arrives as a callback rather than each setter writing its own
// field and calling a push, because those are the two halves that #741 came
// from. A setter that can write m.settings on its own can also forget to push,
// push a snapshot it read too early, or push without the lock -- and every one
// of those failures is silent. Here there is no way to reach the block except
// through this function, so writing a setting and publishing it are one step by
// construction.
//
// Adding a fifth setting is: a field on engineSettings, a line in
// applyEngineSettings, and a SetX that is one call to this.
func (m *Manager) saveEngineSetting(mutate func(*engineSettings)) {
	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()

	m.mu.Lock()
	mutate(&m.settings)
	s := m.settings
	m.mu.Unlock()

	m.applyEngineSettingsAll(s)
}

// publishEngine makes a freshly started engine visible and hands it the current
// settings, with settingsMu held across both so that no save can fall between.
//
// Sync configures an engine BEFORE Start -- it has to, because Start is what
// spawns the loops that read those settings -- and cannot register it until
// Start has succeeded, because a registered engine that failed to start is one
// nothing will ever stop. That leaves a window, the length of a reconcile, in
// which the engine is configured but invisible: a save landing there enumerates
// the engines, does not find this one, and reaches every programme except the
// one the operator just added. It is engineSettings' own failure mode,
// reintroduced by visibility rather than by a forgotten line.
//
// Registering and pushing under settingsMu closes it from both sides. A save
// that got in first is in the snapshot read here; a save that comes later finds
// the engine registered.
func (m *Manager) publishEngine(id int64, eng *Engine) {
	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()

	m.mu.Lock()
	m.engines[id] = eng
	m.mu.Unlock()

	m.applyEngineSettings(eng, m.engineSettingsSnapshot())
}

// SetRelayPortRange moves the manager's relay port pool to [base, base+span).
//
// For tests, and only before Start. Every manager defaults to the same
// 21000-21499 range, so concurrently running test binaries (the whole suite runs
// one per package) hand out the same ports, and a datagram still in flight from
// one process's publisher lands in another's capture socket. A test that asserts
// "nothing has arrived" needs a pool nobody else sends to.
func (m *Manager) SetRelayPortRange(base, span int) {
	m.alloc = relay.NewPortAllocator(base, span)
}

// NewManager builds the manager. No engines exist until Start.
func NewManager(log *slog.Logger, cfg config.Config, store *db.DB, tools *ffmpeg.Tools, bus *events.Broker) *Manager {
	m := &Manager{
		log:     log,
		cfg:     cfg,
		store:   store,
		tools:   tools,
		bus:     bus,
		alloc:   relay.NewPortAllocator(relayPortBase, relayPortSpan),
		drains:  newDrainRegistry(),
		engines: map[int64]*Engine{},
		host:    stats.NewHost(),
	}
	m.settings.alertGate = alerts.NewInstallGate()
	// NO ffprobe and NO storage guard, and both omissions are the point.
	// This instance answers reads — usage, resolve, delete — for the API,
	// which must be able to ask them on an install where no engine is
	// running. Measuring a segment belongs to the engine that recorded it,
	// and halting a recorder belongs to the engine that owns the child;
	// see the pair of comments on Engine's own recman in engine.go.
	//
	// It DOES get the recorder probe, which is why it is built after m: its
	// delete guard has to know whether any recorder is alive, and the halt that
	// stops one with recording.enabled still on lives on the engines, not here.
	m.recman = recording.New(log, store, cfg.RecordingsDir(), func() {
		bus.Publish(events.TypeRecordings, nil)
	}, recording.WithRecorderProbe(m.RecorderRunning), recording.WithWriterProbe(m.WritingFiles))
	// Built here rather than in Start so a Manager that is never started still
	// answers Scheduler() with a real runner: the runs page reads Last() and
	// renders an empty report rather than nothing at all.
	m.sched = scheduler.New(log, store, scheduleActuator{m}, scheduler.WithOnResult(m.onSchedule))
	return m
}

// Tools is the FFmpeg this install detected.
//
// It is a property of the BOX, not of a programme: every engine is handed this
// same pointer. Reading it here rather than off an engine is what lets
// /system, /encoders, /fonts and the upload probe answer on an install with no
// engine running.
func (m *Manager) Tools() *ffmpeg.Tools { return m.tools }

// Host is the process-wide CPU/RAM sampler, running between Start and Stop.
func (m *Manager) Host() *stats.Host { return m.host }

// Scheduler is the install's one schedule runner.
//
// Nil-receiver safe on Runner.Last, so an API reading it before Start renders
// an empty runs report rather than failing. It used to be reached as
// s.eng().Scheduler() -- the DEFAULT engine's -- which reported one
// programme's runs on a multi-source install and, worse, implied there were
// several timetables. There is one. See #526.
func (m *Manager) Scheduler() *scheduler.Runner {
	if m == nil {
		return nil
	}
	return m.sched
}

// Recordings is the shared, read-only view of the recordings directory.
//
// READ-ONLY MEANS "does not drive a recorder": it indexes, measures usage,
// confines paths and deletes indexed files, all of which are properties of the
// directory rather than of a programme. It deliberately carries neither the
// ffprobe measurement nor the storage guard the engines' own managers do.
//
// Recordings outlive the source that made them -- recordings.source_id is ON
// DELETE SET NULL by design -- so the library, the clip editor and the
// downloads must keep working when the engine that wrote them is long gone.
func (m *Manager) Recordings() *recording.Manager { return m.recman }

// warnAboutUnreadableStreamKeys says at boot how many destinations this
// install's secret key cannot open.
//
// THE SILENT PATH THIS CLOSES IS A RESTORE. secrets.LoadOrCreate mints a fresh
// random key whenever secret.key is absent, and says nothing when it does --
// which is correct on a first boot and catastrophic on a restored data
// directory whose backup copied polyemesis.db and not the key beside it.
// Nothing fails. The server starts, the API answers, the destinations are all
// there, and every one of them holds a stream key sealed under a secret that no
// longer exists. The restore reads as a success right up to the moment somebody
// tries to go live, which is the worst possible moment to find out.
//
// WARNING, NOT CONTROL, and the choice is deliberate. Refusing to start would
// make this unmissable and would also mean that an install with one dead
// destination among twenty cannot serve the nineteen -- or the screen the
// operator needs in order to fix the one. Off the air is not a safer place to
// be than on it with a warning. So it comes up, and it says the number and the
// names, at ERROR level because "your restore did not restore" is not
// housekeeping.
//
// It never blocks the boot. A count that cannot be taken is logged and dropped:
// a failed diagnostic must not be the reason a server does not start.
func (m *Manager) warnAboutUnreadableStreamKeys() {
	if m.store == nil {
		return
	}
	names, err := m.store.UnreadableStreamKeys()
	if err != nil {
		m.log.Warn("could not check whether the destination stream keys are readable", "err", err)
		return
	}
	if len(names) == 0 {
		return
	}
	m.log.Error("destination stream keys cannot be decrypted with this install's secret key; "+
		"these destinations will fail to open. This is what a data directory restored "+
		"without its secret.key looks like: a new key was generated in its place and the "+
		"stored keys were sealed under the old one. Restore secret.key from the backup, or "+
		"re-enter the stream key on each destination",
		"destinations", len(names), "names", names)
}

// Start brings up an engine for every source.
//
// A source that fails to start does not stop the others. With several
// programmes on one install, one misconfigured ingest -- a port already taken,
// say -- must not take the rest off the air; that would make adding a source a
// risk to everything already running.
func (m *Manager) Start(ctx context.Context) error {
	hostCtx, stopHost := context.WithCancel(ctx)
	m.mu.Lock()
	m.ctx = ctx
	m.started = true
	m.stopped = false
	m.hostStop = stopHost
	m.mu.Unlock()

	// FIRST, so it is in the log above the noise of everything coming up.
	m.warnAboutUnreadableStreamKeys()

	// Before any engine can start a delayed destination: a previous process's
	// delay spill is an old programme, and nothing may ever release it (#11).
	sweepDelayRoot(m.cfg.DataDir)

	// Before the engines and outside the error paths below: the resource
	// sampler describes the box, so it is worth having on an install where not
	// one source came up -- that is exactly the install an operator is staring
	// at the monitoring page of.
	go m.host.Run(hostCtx)

	// Beside the sampler, and for the same reason: a timetable describes the
	// box. It runs even on an install where no engine came up, because a
	// schedule that should have enabled a destination at 19:00 must still mark
	// its occurrence -- otherwise the window is missed and fires late on the
	// next sweep after the engine recovers, putting a programme on air an hour
	// after the show ended.
	go m.sched.Run(hostCtx)

	// Listeners BEFORE engines. This used to be the other way round, with a
	// comment about the token lookup needing to see the engines -- but the
	// lookups resolve m.Engine(id) at connect time, so they were always late-
	// bound and the dependency did not exist.
	//
	// The order does matter, in the opposite direction, and only for RTMP: an
	// RTMP source's ingest child DIALS rtmp://127.0.0.1:1935/live/<token>, so
	// starting the engines first means every one of those children gets
	// connection-refused and crash-loops against a 500ms backoff until the
	// listener binds. Transient at startup, permanent if 1935 never binds at
	// all, and in both cases it fills the log with a failure that has nothing
	// to do with the source.
	m.reconcileSharedIngest()
	if err := m.Sync(); err != nil {
		return err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	// TWO DIFFERENT STATES, and this used to refuse both.
	//
	// No sources at all is a fresh install, and it is now a normal way to
	// boot: the operator has not created their first programme yet, and the
	// screen that lets them do so is served by the API this refusal used to
	// prevent from starting. Failing here left them with a process that exits
	// and a log line, which is the one outcome from which they cannot recover.
	//
	// Sources that all failed to build is the other, and it stays an error.
	// Sync logs and continues per source (see the loop it runs), so without
	// this the process would come up looking healthy while publishing nothing,
	// and the operator would find out from the platform.
	if len(m.order) > 0 && len(m.engines) == 0 {
		return fmt.Errorf("no sources to start")
	}
	return nil
}

// sourceSetOf returns the ids of rows as a set, and as a slice in table order.
func sourceSetOf(rows []*db.Source) (map[int64]bool, []int64) {
	want := make(map[int64]bool, len(rows))
	order := make([]int64, 0, len(rows))
	for _, s := range rows {
		want[s.ID] = true
		order = append(order, s.ID)
	}
	return want, order
}

// missingSourceIDs lists the ids in rows that have no engine yet. The caller
// must hold m.mu.
func missingSourceIDs(rows []*db.Source, engines map[int64]*Engine) []int64 {
	var missing []int64
	for _, s := range rows {
		if _, ok := engines[s.ID]; !ok {
			missing = append(missing, s.ID)
		}
	}
	return missing
}

// noteRetiring records the alerts notifier of an engine that has just left the
// map, so its totals stay counted until it is retired. The caller must hold
// m.mu.
func (m *Manager) noteRetiring(n *alerts.Notifier) {
	if n == nil {
		return
	}
	if m.retiring == nil {
		m.retiring = map[*alerts.Notifier]struct{}{}
	}
	m.retiring[n] = struct{}{}
}

// newEngineFor builds the engine for one source and wires in the manager's
// shared pieces. It does not start the engine.
func (m *Manager) newEngineFor(id int64) (*Engine, error) {
	eng, err := New(m.log, m.cfg, m.store, m.tools, m.bus, id, m.alloc, m.host)
	if err != nil {
		return nil, err
	}
	// The SRT link probe for degraded-link failover (#6). Before Start,
	// because the selector sweep that reads it starts there; it reads the
	// listener through the manager on every call, so a rebind on a port
	// change is picked up without re-wiring any engine.
	eng.linkProbe = m.srtLinkHealth
	// Before Start, and through the ONE function every save also goes
	// through: a setting this path forgot would work on every engine the
	// operator already had and silently not on the one they just added.
	// See engineSettings.
	m.applyEngineSettings(eng, m.engineSettingsSnapshot())
	// Before Start, so no destination this engine starts can miss a drain
	// of the same id in another programme.
	eng.drains = m.drains
	// Before Start, which is what begins its sweep.
	eng.recman.SetWriterProbe(m.WritingFiles)
	return eng, nil
}

// Sync makes the set of running engines match the sources table, starting
// engines for new sources and stopping those whose source has gone.
func (m *Manager) Sync() error {
	// One at a time, for the whole of it. See Manager.syncMu: the window
	// between deciding an engine is missing and publishing the one we built is
	// wide enough for a second caller to decide the same thing.
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	// Entries a concurrent recorder stop kept past their engine's Stop are
	// dropped here as well as in RecorderRunning, so a set the delete guard
	// never reads cannot grow.
	m.pruneStopping()

	rows, err := m.store.ListSources()
	if err != nil {
		return err
	}

	m.mu.Lock()
	ctx, started := m.ctx, m.started
	want, order := sourceSetOf(rows)
	m.order = order

	// Stop first, so a source that was deleted releases its ports and its
	// listener before a new one possibly claims the same numbers.
	var stopping []*Engine
	for id, eng := range m.engines {
		if !want[id] {
			stopping = append(stopping, eng)
			delete(m.engines, id)
			m.markStopping(eng)
			// In the same critical section as the delete, so no reader of
			// the totals ever sees this engine in neither place.
			m.noteRetiring(eng.Alerts())
		}
	}
	missing := missingSourceIDs(rows, m.engines)
	m.mu.Unlock()

	for _, eng := range stopping {
		m.stopEngine(eng)
		m.retireAlerts(eng.Alerts())
	}
	if !started {
		return nil
	}

	for _, id := range missing {
		eng, err := m.newEngineFor(id)
		if err != nil {
			m.log.Error("cannot build engine for source", "source", id, "err", err)
			continue
		}
		if !m.startTracked(ctx, eng, eng.Start) {
			continue
		}
		// Registering and re-pushing are ONE step, because a save that ran
		// while this engine was starting could not have seen it. See
		// publishEngine.
		m.publishEngine(id, eng)
		m.mu.Lock()
		delete(m.stopping, eng)
		m.mu.Unlock()
	}
	return nil
}

// startTracked runs start for an engine that is in no map yet, and reports
// whether it succeeded. Start can launch a recorder before it fails, so the
// engine is tracked as stopping from BEFORE start until either the caller has
// published it (and drops the entry) or it has been stopped here.
func (m *Manager) startTracked(ctx context.Context, eng *Engine, start func(context.Context) error) bool {
	m.mu.Lock()
	m.markStopping(eng)
	m.mu.Unlock()
	if err := start(ctx); err != nil {
		m.log.Error("cannot start engine for source", "source", eng.SourceID(), "err", err)
		m.stopEngine(eng)
		return false
	}
	return true
}

// reconcileSharedIngest brings the one-port listeners up or down to match the
// settings, and rebinds them when a port changes.
//
// They live on the manager because each is ONE listener for every source: an
// engine could not own one without owning the other engines' traffic.
func (m *Manager) reconcileSharedIngest() {
	// Same lock as Sync, for the same reason: the read of m.srt/m.rtmp and the
	// write back are separated by an actual bind, and two callers racing there
	// each start a listener while only one survives in the field.
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	// A STOPPED MANAGER BINDS NOTHING. Checked under syncMu, which StopWithin
	// also takes to set the flag, so a reconcile is either wholly before the
	// stop (and its listeners are the ones StopWithin closes) or wholly after
	// it (and does nothing) -- never one that binds after the close.
	m.mu.RLock()
	stopped := m.stopped
	m.mu.RUnlock()
	if stopped {
		return
	}

	st, err := m.store.GetSettings()
	if err != nil {
		m.log.Warn("cannot read shared-ingest settings", "err", err)
		return
	}

	m.mu.Lock()
	srt, srtAddr := m.srt, m.srtAddr
	rtmp, rtmpAddr := m.rtmp, m.rtmpAddr
	m.mu.Unlock()

	srt, srtAddr = reconcileListener(listenerWant{log: m.log, proto: "srt", port: st.Listeners.SRTPort, wanted: true}, srt, srtAddr,
		(*srtserver.Server).Stop,
		func(addr string) (*srtserver.Server, error) {
			s := srtserver.New(m.log, addr, m.lookupToken)
			s.SetPeerHost(m.srtPeerHost)
			s.SetRevalidateLookup(m.lookupTokenE)
			return s, s.Start()
		})
	// BOTH LISTENERS BIND, ALWAYS. The port is the switch, not the source list.
	//
	// RTMP used to bind only when some enabled source was configured for it,
	// which preserved what `ffmpeg -listen 1` did before this package existed.
	// SRT bound unconditionally, which preserved what IT did. Neither was a
	// policy: they were two different histories, and the asymmetry showed. A
	// fresh install that has not chosen an ingest mode still opened 6000 — the
	// exact thing the old comment here justified NOT doing for 1935.
	//
	// Symmetry is also what the ecosystem does and what this project already
	// documents: datarhei Restreamer publishes 1935 and 6000 together, and
	// docs/HARDWARE.md and docs/TROUBLESHOOTING.md have always told operators to
	// run `-p 6000:6000/udp -p 1935:1935`. Binding only one of them made our own
	// install instructions describe a port that might not be listening.
	//
	// The exposure this adds is small and bounded. Both listeners refuse an
	// unknown token or key in constant time, both require Target.Ready before
	// admitting anything, and a connection that opens and says nothing dies on
	// the handshake timeout. What changes is that a host with no firewall now
	// has 1935 reachable where the source list used to close it by accident —
	// so `install.sh`'s RTMP prompt, which controls the ufw rule and the
	// compose publish, is now the only thing that decides reachability. It was
	// always the thing that SAID it did.
	//
	// Port 0 remains the explicit off switch for either protocol.
	rtmpPort := st.Listeners.RTMPPort
	rtmp, rtmpAddr = reconcileListener(listenerWant{log: m.log, proto: "rtmp", port: rtmpPort, wanted: true}, rtmp, rtmpAddr,
		(*rtmpserver.Server).Stop,
		func(addr string) (*rtmpserver.Server, error) {
			s := rtmpserver.New(m.log, addr, m.lookupStreamKey)
			s.SetRevalidateLookup(m.lookupStreamKeyE)
			// PUBLISHED BEFORE Start, because Start begins accepting and the
			// Ready gate in lookupStreamKey reads m.rtmp: between Start and the
			// assignment below, a publisher that arrived would find rtmp == nil,
			// score Ready false, and be refused by a listener that was up. The
			// window is microseconds, but before Ready consulted the listener it
			// did not exist at all.
			//
			// Setting it early is safe if Start fails: reconcileListener returns
			// nil for the server on error and the assignment below overwrites
			// this with that nil.
			m.mu.Lock()
			m.rtmp = s
			m.mu.Unlock()
			return s, s.Start()
		})

	m.mu.Lock()
	m.srt, m.srtAddr = srt, srtAddr
	m.rtmp, m.rtmpAddr = rtmp, rtmpAddr
	bonded, bondedAddr, bondedUp := m.srtla, m.srtlaAddr, m.srtlaUpstream
	m.mu.Unlock()

	// The SRTLA receiver, AFTER the SRT listener because it forwards into it,
	// and off whenever that listener is down: it would have nowhere to deliver.
	// An SRT port change restarts it too -- the upstream is fixed at New -- or
	// it would go on forwarding to a port nothing listens on.
	upstream := ""
	if srt != nil {
		upstream = fmt.Sprintf("127.0.0.1:%d", st.Listeners.SRTPort)
	}
	if bonded != nil && bondedUp != upstream {
		bonded.Stop()
		m.log.Info("srtla receiver stopped", "reason", "the srt listener it forwards to moved")
		bonded, bondedAddr = nil, ""
	}
	bonded, bondedAddr = reconcileListener(listenerWant{log: m.log, proto: "srtla", port: st.Listeners.SRTLAPort,
		wanted: st.Listeners.SRTLAPort != 0 && upstream != ""}, bonded, bondedAddr,
		(*srtla.Server).Stop,
		func(addr string) (*srtla.Server, error) {
			s := srtla.New(m.log, srtla.Config{Listen: addr, Upstream: upstream})
			return s, s.Start()
		})
	m.mu.Lock()
	m.srtla, m.srtlaAddr, m.srtlaUpstream = bonded, bondedAddr, upstream
	m.mu.Unlock()
}

// SRTLAGroups reports the bonding receiver's groups and links, nil when it is
// off.
func (m *Manager) SRTLAGroups() []srtla.GroupStats {
	m.mu.RLock()
	srv := m.srtla
	m.mu.RUnlock()
	if srv == nil {
		return nil
	}
	return srv.Stats()
}

// srtPeerHost names a connecting SRT peer for the listener's wrong-token
// lockout. A bonded publisher arrives from the SRTLA receiver's loopback
// socket, so it is named after the sender that created its group instead --
// otherwise one sender guessing tokens would lock every bonded encoder out.
func (m *Manager) srtPeerHost(addr net.Addr) string {
	if ua, ok := addr.(*net.UDPAddr); ok && ua.IP.IsLoopback() {
		m.mu.RLock()
		srv := m.srtla
		m.mu.RUnlock()
		if srv != nil {
			if host, ok := srv.SenderHost(addr.String()); ok {
				return "srtla:" + host
			}
		}
	}
	return authgate.PeerHost(addr)
}

// reconcileListener brings one shared listener to match its configured port,
// returning what is bound afterwards and at which address.
//
// Written once and instantiated twice rather than copied, because the port
// validation, the rebind-on-change and the bind-failure handling are the same
// three decisions for both protocols. Two near-copies drift on the next fix to
// any of them, and what drift produces here -- one protocol quietly not
// rebinding after a port change -- is invisible until an operator's encoder
// cannot connect and the settings page says it should.
//
// Generic over the server type rather than over an interface so that `cur` can
// be compared against nil: a nil *srtserver.Server placed in an interface is
// not a nil interface, and that trap is exactly how a "no listener" state turns
// into a nil dereference.
// listenerWant is what one shared listener should be: the logger, the protocol
// name for log lines, the configured port, and whether it is wanted at all.
type listenerWant struct {
	log   *slog.Logger
	proto string
	port  int
	// wanted separates "this listener is deliberately off" from "this port is
	// wrong". Overloading port 0 for both conflated a fresh install that simply
	// has no RTMP source with a misconfiguration, and logged an ERROR about a
	// port nobody set on every startup.
	wanted bool
}

func reconcileListener[T any](
	want listenerWant,
	cur *T, curAddr string,
	stop func(*T),
	start func(addr string) (*T, error),
) (*T, string) {
	log, proto, port, wanted := want.log, want.proto, want.port, want.wanted
	// The store does not validate -- Settings.Validate runs in the API handler
	// -- so the manager is the last place between a stored value and a bound
	// socket, and it has to check. Port 0 is the one that matters: it is not
	// an error to the kernel, it means "any free port", so a zero here would
	// bind something random, report itself as listening, and tell the operator
	// their token is enforced while nothing they could publish to exists.
	//
	// There is no longer an "off" to fall back to: these listeners ARE the
	// ingest, on both protocols. An out-of-range port is therefore an error
	// that leaves nothing bound, not a quiet downgrade to something else.
	ok := wanted && port >= 1 && port <= 65535
	if wanted && !ok {
		log.Error("ingest not started: listener port out of range", "proto", proto, "port", port)
	}
	addr := fmt.Sprintf(":%d", port)

	if cur != nil && (!ok || curAddr != addr) {
		stop(cur)
		log.Info("one-port ingest stopped", "proto", proto)
		cur = nil
	}
	if !ok {
		return nil, ""
	}
	if cur != nil {
		return cur, curAddr
	}

	srv, err := start(addr)
	if err != nil {
		// A listener that cannot bind must not take the engines -- or the other
		// protocol's listener -- down with it. An install whose 1935 is held by
		// something else still ingests over SRT, and saying so in the log is
		// the only way anyone finds out.
		log.Error("one-port ingest could not start", "proto", proto, "addr", addr, "err", err)
		return nil, ""
	}
	return srv, addr
}

// lookupToken resolves a publish token to the source that owns it, in constant
// time across every candidate.
//
// The scan covers both the live token and a rotated-out one inside its grace
// window, which is what lets a rotation happen without cutting off an encoder
// already publishing.
func (m *Manager) lookupToken(token string) (srtserver.Target, bool) {
	t, ok, err := m.lookupTokenE(token)
	if err != nil {
		m.log.Warn("cannot read sources for an srt publish attempt", "err", err)
		return srtserver.Target{}, false
	}
	return t, ok
}

// lookupTokenE is lookupToken that says when it could not answer. The live
// publishers' revalidation needs the difference: "the sources table could not
// be read" must never count as "this token was revoked" (poka-yoke audit
// 2026-11-04 review), or one locked database would drop every encoder.
func (m *Manager) lookupTokenE(token string) (srtserver.Target, bool, error) {
	rows, err := m.store.ListSources()
	if err != nil {
		return srtserver.Target{}, false, err
	}
	now := time.Now()
	type key struct {
		id     int64
		backup bool
	}
	targets := make([]srtserver.Target, 0, len(rows))
	tokens := make(map[key][]string, len(rows))
	for _, s := range rows {
		var sink srtserver.Receiver
		// A nil *relay.Hub in an interface is not a nil interface, so the engine
		// lookup has to be spelled out rather than assigned straight through --
		// otherwise a source with no engine would present a non-nil Sink and the
		// listener would accept a stream into nothing.
		//
		// AND ONLY FOR A SOURCE SET TO SRT, the counterpart of the RTMP
		// listener's Ready. This used to hand every running engine's hub to the
		// shared SRT port whatever the source's ingest mode, so an SRT publish
		// was admitted into an RTMP source (whose hub its RTMP ingest child is
		// already writing -- two muxers interleaved into one stream), into a
		// pull source, and into one whose ingest was never chosen, which is
		// what the console's create form made through 0.10.0. The API meanwhile
		// reported all three tokenEnforced:false with no publish URL. A nil Sink
		// is refused with REJ_RESOURCE, the same as a source with no pipeline,
		// which from an SRT encoder's side is exactly what it is.
		//
		// Those unchosen sources were in practice SRT sources -- this port was
		// the only way anything reached them -- so refusing them here would have
		// cut off their encoders on upgrade. db.MigrateUnsetSourceIngestMode
		// sets them to SRT on Open, and handleCreateSource now makes SRT from
		// {name}; this gate keeps refusing unset for anything that bypasses both.
		if eng := m.Engine(s.ID); eng != nil && s.Ingest.Mode == db.IngestSRT {
			sink = eng.Hub()
		}
		targets = append(targets, srtserver.Target{
			SourceID:   s.ID,
			Name:       s.Name,
			Enabled:    s.Enabled,
			Passphrase: s.Ingest.SRT.Passphrase,
			Sink:       sink,
		})
		valid := s.ValidTokens(now)
		tokens[key{s.ID, false}] = valid

		// The failover standby, addressed by "<token>.backup" on this same
		// listener. Derived rather than stored: one secret per source is one
		// thing to rotate, one thing to leak, and one thing to explain -- and
		// rotating the source's token moves the backup's address with it.
		//
		// Only when the standby is configured for SRT, for the reason the
		// primary's Sink above is: an RTMP standby's hub is fed by its RTMP
		// backup child, and lookupStreamKey already gates it the same way.
		if eng := m.Engine(s.ID); eng != nil && eng.Settings().Failover.Backup.Mode == db.IngestSRT {
			if target, suffixed, ok := backupSRTTarget(s, eng, valid); ok {
				targets = append(targets, target)
				tokens[key{s.ID, true}] = suffixed
			}
		}
	}
	t, ok := srtserver.ConstantTimeLookup(
		func() []srtserver.Target { return targets },
		func(t srtserver.Target) []string { return tokens[key{t.SourceID, t.Backup}] },
	)(token)
	return t, ok, nil
}

// backupSRTTarget is the SRT listener target for a source's failover standby,
// and the standby's suffixed tokens. ok is false when the standby has no hub
// yet, in which case nothing is added for it.
func backupSRTTarget(s *db.Source, eng *Engine, valid []string) (srtserver.Target, []string, bool) {
	bh := eng.BackupHub()
	if bh == nil {
		return srtserver.Target{}, nil, false
	}
	suffixed := make([]string, 0, len(valid))
	for _, t := range valid {
		suffixed = append(suffixed, t+backupTokenSuffix)
	}
	// THE BACKUP'S OWN PASSPHRASE, not the primary's.
	//
	// failover.backup.srt.passphrase is operator-settable and
	// VALIDATED (db.Settings, the same 10..79 rule SRT imposes), so
	// setting it looks exactly like configuring a distinct secret
	// for the standby. Enforcing s.Ingest.SRT.Passphrase here meant
	// it was stored, validated, reported applied -- and checked
	// against the wrong secret. A backup encoder holding the
	// passphrase the operator gave it was refused, and one holding
	// the PRIMARY's was admitted.
	//
	// Falls back to the primary when unset, which is what an install
	// that never configured a separate one already relies on.
	pass := s.Ingest.SRT.Passphrase
	if bp := eng.Settings().Failover.Backup.SRT.Passphrase; bp != "" {
		pass = bp
	}
	return srtserver.Target{
		SourceID:   s.ID,
		Name:       s.Name + " (backup)",
		Enabled:    s.Enabled,
		Passphrase: pass,
		Sink:       bh,
		Backup:     true,
	}, suffixed, true
}

// backupTokenSuffix turns a source's publish token into its standby's address.
// A suffix rather than a second secret: see lookupToken.
const backupTokenSuffix = ".backup"

// lookupStreamKey resolves an RTMP publish path to the source that owns it.
//
// The SAME addressing as SRT, deliberately: `rtmp://host:1935/live/<token>` and
// `srt://host:6000?streamid=<token>` are one concept in two spellings, and
// `<token>.backup` reaches the standby on either. The alternative on the table
// was ingest.rtmp.streamKey, and it cannot be an address: DefaultSettings used
// to hand every source the identical key "stream", nothing in the schema or the
// validator made it unique, and it cannot be rotated without an operator
// editing a text field and cutting their encoder off mid-broadcast. A token is
// 192 bits of crypto/rand, unique, rotatable with a grace window, and never
// logged.
//
// Structural difference from lookupToken worth knowing about:
// rtmpserver.ConstantTimeLookup takes a PREBUILT map while srtserver's takes
// two closures and a token slice per target. The rotation grace has to survive
// either way, so it is expressed here by inserting ONE MAP ENTRY PER VALID
// TOKEN, all pointing at the same Target. Still constant-time -- the map is
// bookkeeping, the comparison inside is what has to not short-circuit.
func (m *Manager) lookupStreamKey(key string) (rtmpserver.Target, bool) {
	t, ok, err := m.lookupStreamKeyE(key)
	if err != nil {
		m.log.Warn("cannot read sources for an rtmp publish attempt", "err", err)
		return rtmpserver.Target{}, false
	}
	return t, ok
}

// lookupStreamKeyE is lookupStreamKey that says when it could not answer; see
// lookupTokenE.
func (m *Manager) lookupStreamKeyE(key string) (rtmpserver.Target, bool, error) {
	rows, err := m.store.ListSources()
	if err != nil {
		return rtmpserver.Target{}, false, err
	}
	now := time.Now()
	targets := make(map[string]rtmpserver.Target, len(rows)*2)
	// Snapshotted once, outside the loop and outside this server's own lock.
	// Taken before the loop so every target in one lookup answers against the
	// same listener.
	m.mu.RLock()
	rtmp := m.rtmp
	m.mu.RUnlock()

	primaries := make(map[int64]rtmpserver.Target, len(rows))
	for _, s := range rows {
		// Ready is the counterpart of srtserver's `Sink != nil`: it must mean an
		// RTMP SUBSCRIBER exists for this source, not merely that an engine
		// does.
		//
		// `eng != nil` alone was wrong, and wrong in the direction that hides
		// itself. Every source got a Ready RTMP target regardless of its ingest
		// mode, but reconcileIngest takes an early return for IngestSRT and
		// spawns no RTMP subscriber — so publishing to an SRT-only source's
		// token was ADMITTED into a stream with no reader, and flipped the
		// Sources page to "publishing" while that source's real SRT encoder
		// might be down. The backup branch below already gated on mode; this
		// one did not, and its own comment described the bug it had.
		// CONFIRMED SUBSCRIBED, not "the database says rtmp".
		//
		// The comment above is the contract and the expression below used to
		// miss it by one step: an engine record plus a stored mode says a
		// subscriber SHOULD exist, never that one does. Between the two sits
		// every state where reconcileIngest spawned nothing or the child is
		// crash-looping — including its own early return for a source with no
		// publish token. In all of them a publisher was admitted, held a clean
		// session for as long as it liked, and delivered into a stream with no
		// reader. Nothing logged an error, because from the server's side
		// nothing had gone wrong.
		//
		// Asking the listener whether anyone is actually reading closes it. The
		// ingest child dials in when the source is enabled, well before an
		// operator hits Start in their encoder, so the ordinary case is that the
		// subscriber is already waiting and this is true — see the note in
		// serveSubscriber about subscribe-before-publish being the normal order.
		eng := m.Engine(s.ID)
		subscribed := rtmp != nil && rtmp.HasSubscriber(s.ID, false)
		// Pending is the same expression WITHOUT the subscriber: an engine
		// exists and the mode says reconcileIngest will dial this listener, so
		// a missing subscriber is a child in the middle of respawning rather
		// than a permanent state. That distinction is the listener's whole
		// basis for deciding a not-ready verdict is worth waiting on -- an
		// SRT-mode source is registered here too, and waiting for one to become
		// RTMP-ready is waiting forever.
		expected := eng != nil && s.Ingest.Mode == db.IngestRTMP
		primary := rtmpserver.Target{
			SourceID: s.ID,
			Name:     s.Name,
			Enabled:  s.Enabled,
			Ready:    expected && subscribed,
			Pending:  expected,
		}
		primaries[s.ID] = primary
		for _, tok := range s.ValidTokens(now) {
			targets[tok] = primary
		}

		// The standby, on the same listener, addressed by "<token>.backup". Its
		// subscriber is a child of this engine, so it only exists when the
		// engine does and when failover is actually configured to use RTMP --
		// registering it otherwise would accept a backup encoder into a stream
		// with no reader, which is the failure Ready exists to prevent.
		if eng == nil {
			continue
		}
		if backup, tokens, ok := backupRTMPTarget(s, eng, rtmp, now); ok {
			for _, tok := range tokens {
				targets[tok+backupTokenSuffix] = backup
			}
		}
	}
	addLegacyKeys(targets, primaries, rows)
	t, ok := rtmpserver.ConstantTimeLookup(targets)(key)
	return t, ok, nil
}

// addLegacyKeys answers each source's pre-one-port stream key with that
// source's primary target. Copied from the primary rather than rebuilt, so a
// source's two addresses cannot disagree about Enabled or Ready.
func addLegacyKeys(targets map[string]rtmpserver.Target, primaries map[int64]rtmpserver.Target, rows []*db.Source) {
	for id, legacy := range legacyRTMPKeys(rows) {
		if primary, ok := primaries[id]; ok {
			targets[legacy] = primary
		}
	}
}

// backupRTMPTarget is the RTMP listener target for a source's failover standby,
// and the standby's tokens, which the caller suffixes. ok is false when failover
// does not run the standby over RTMP.
func backupRTMPTarget(s *db.Source, eng *Engine, rtmp *rtmpserver.Server, now time.Time) (rtmpserver.Target, []string, bool) {
	fo := eng.Settings().Failover
	if !fo.Enabled || !fo.Backup.Enabled || fo.Backup.Mode != db.IngestRTMP {
		return rtmpserver.Target{}, nil, false
	}
	backup := rtmpserver.Target{
		SourceID: s.ID,
		Name:     s.Name + " (backup)",
		Enabled:  s.Enabled,
		Backup:   true,
		// Asked of the listener, exactly as the primary in lookupStreamKeyE asks
		// it. This was an unconditional `true` while the comment in
		// lookupStreamKeyE described the opposite contract: the configuration says a backup
		// subscriber SHOULD exist, never that one does. A backup ingest child
		// that never spawned or is crash-looping left the standby address
		// admitting publishers into a stream with no reader -- the same
		// green-encoder-no-output failure Ready exists to prevent, fixed for
		// the primary in this same change and missed here.
		Ready: rtmp != nil && rtmp.HasSubscriber(s.ID, true),
		// Reaching here already means the engine exists and failover is
		// configured to use RTMP, which are exactly the conditions under
		// which a backup subscriber gets spawned. The two early exits above
		// are what would otherwise have made this false.
		Pending: true,
	}
	return backup, s.ValidTokens(now), true
}

// legacyRTMPKeys maps each source that still answers to its pre-one-port stream
// key. Sources without one are absent.
//
// It exists to keep an upgrading install's encoder on the air. Before
// internal/rtmpserver an RTMP source was addressed by
// `rtmp://host:1935/<app>/<ingest.rtmp.streamKey>`, and checkRTMPExclusive
// guaranteed at most one such source per install. Moving the address to the
// token breaks that encoder on restart, and breaks it SILENTLY: RTMP carries no
// typed rejection reason, so OBS says "could not connect" and nothing anywhere
// says why. Honouring the stored key as a second address costs one map entry
// and takes nobody's broadcast off the air.
//
// It cannot grow into a liability. DefaultSettings mints no stream key, so only
// rows written by an older build carry one, and clearing the field retires it.
//
// Two gates, both load-bearing:
//
//   - A key claimed by more than one source answers for NONE of them.
//     Resolving it arbitrarily is exactly the "one source answering for
//     another" failure this whole change exists to remove, and it is reachable
//     by hand because two operator-typed keys can match.
//   - A key that matches any token, live or lapsed, primary or standby, is
//     refused. Otherwise it could shadow the address the Sources page is
//     telling someone to use. Costs an upgrading install nothing: a 192-bit
//     random string is not what anyone typed into a stream-key box.
func legacyRTMPKeys(rows []*db.Source) map[int64]string {
	claims, reserved := rtmpKeyClaims(rows)
	out := map[int64]string{}
	for _, s := range rows {
		key := s.Ingest.RTMP.StreamKey
		if s.Ingest.Mode != db.IngestRTMP || key == "" {
			continue
		}
		if claims[key] != 1 || reserved[key] {
			continue
		}
		out[s.ID] = key
	}
	return out
}

// rtmpKeyClaims counts how many RTMP-mode sources claim each stream key, and
// collects every token (live, lapsed, and their standby addresses) as reserved.
func rtmpKeyClaims(rows []*db.Source) (claims map[string]int, reserved map[string]bool) {
	claims = map[string]int{}
	reserved = map[string]bool{}
	for _, s := range rows {
		if s.Ingest.Mode == db.IngestRTMP && s.Ingest.RTMP.StreamKey != "" {
			claims[s.Ingest.RTMP.StreamKey]++
		}
		for _, t := range []string{s.Token, s.PrevToken} {
			if t == "" {
				continue
			}
			reserved[t] = true
			reserved[t+backupTokenSuffix] = true
		}
	}
	return claims, reserved
}

// LegacyRTMPKey reports the pre-one-port stream key that still reaches this
// source, or "" when none does.
//
// Surfaced so the Sources page can say so. An operator publishing to a
// grandfathered address needs to be told it is one, or the URL on their screen
// and the URL in their encoder disagree forever with nothing to say which is
// real.
func (m *Manager) LegacyRTMPKey(sourceID int64) string {
	rows, err := m.store.ListSources()
	if err != nil {
		return ""
	}
	return legacyRTMPKeys(rows)[sourceID]
}

// SRTLinks reports uplink health for every publisher on the shared SRT
// listener.
func (m *Manager) SRTLinks() []srtserver.LinkStats {
	m.mu.RLock()
	srv := m.srt
	m.mu.RUnlock()
	if srv == nil {
		return nil
	}
	return srv.Stats()
}

// srtLinkHealth is one publisher's RTT and interval loss from the shared SRT
// listener, for an engine's degraded-link monitor. False when the listener is
// down or that slot has nobody publishing over SRT -- which is also every RTMP
// and pull primary, and is what makes their RTT and loss thresholds inert.
func (m *Manager) srtLinkHealth(sourceID int64, backup bool) (linkHealth, bool) {
	m.mu.RLock()
	srv := m.srt
	m.mu.RUnlock()
	if srv == nil {
		return linkHealth{}, false
	}
	l, ok := srv.Link(sourceID, backup)
	if !ok {
		return linkHealth{}, false
	}
	return linkHealth{rttMs: l.RTTMs, lossPct: l.LossPercent}, true
}

// RTMPLinks reports the live publishers on the shared RTMP listener.
//
// Separate from SRTLinks, and returning a different type, because the two
// carry genuinely different facts rather than the same ones under different
// names: SRT reports RTT, loss and retransmits because the protocol measures
// them, and TCP has no such numbers to report. Merging them would mean a
// half-empty struct for every RTMP source and a reader unable to tell "zero
// loss" from "loss is not a thing here".
func (m *Manager) RTMPLinks() []rtmpserver.LinkStats {
	m.mu.RLock()
	srv := m.rtmp
	m.mu.RUnlock()
	if srv == nil {
		return nil
	}
	return srv.Stats()
}

// SharedIngestPublishing reports whether one source has a live publisher on
// either shared listener.
//
// Protocol-neutral on purpose, and it now means what its name says: the caller
// is asking "is an encoder feeding this programme", which is one question
// regardless of what the encoder speaks. It used to consult SRT only, which was
// the same answer only because RTMP had no shared listener to consult.
func (m *Manager) SharedIngestPublishing(sourceID int64) bool {
	m.mu.RLock()
	srt, rtmp := m.srt, m.rtmp
	m.mu.RUnlock()
	return (srt != nil && srt.Publishing(sourceID)) ||
		(rtmp != nil && rtmp.Publishing(sourceID))
}

// Reconcile syncs the engine set, then reconciles each engine.
//
// Every engine is reconciled even when one fails, and the first error is
// returned afterwards: stopping at the first failure would leave the
// programmes after it in the map un-reconciled for reasons that have nothing
// to do with them.
func (m *Manager) Reconcile() error {
	// Before Sync, for the reason Start gives: an engine started against an
	// unbound RTMP port has its ingest child crash-looping on connection-
	// refused. The lookups are late-bound, so nothing is lost by binding first.
	m.reconcileSharedIngest()
	if err := m.Sync(); err != nil {
		return err
	}
	var firstErr error
	for _, eng := range m.Engines() {
		if err := eng.Reconcile(); err != nil {
			m.log.Error("reconcile failed", "source", eng.SourceID(), "err", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Stop shuts every engine down.
// Stop tears every engine down within ShutdownBudget.
func (m *Manager) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), ShutdownBudget)
	defer cancel()
	m.StopWithin(ctx)
}

// StopWithin tears every engine down inside the caller's deadline.
func (m *Manager) StopWithin(ctx context.Context) {
	// Under syncMu, so a reconcileSharedIngest already binding finishes first
	// and every later one sees the flag. syncMu is held only by Sync and
	// reconcileSharedIngest, neither of which calls this, so it cannot
	// deadlock against its own caller.
	m.syncMu.Lock()
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
	m.syncMu.Unlock()

	m.mu.Lock()
	// Captured here, stopped at the BOTTOM of this function. The ordering is
	// the whole point and it is not obvious, so:
	//
	// srtserver.Stop closes every established publisher, and that publisher's
	// read loop is the only thing calling Sink.Deliver -- it is what feeds the
	// engine hub, and through it every relay subscriber. Stopping it here, as
	// this used to, cut the feed BEFORE Engine.Stop had signalled a single
	// child. Each of those children is an FFmpeg reading udp://127.0.0.1:...,
	// and an FFmpeg blocked in a read on a source that has gone quiet does not
	// act on SIGTERM. All of them missed the 8s grace and were killed as a
	// group.
	//
	// The recorder is where that showed. Measured twice on a live host: the
	// .mkv did not grow by a single byte across the stop -- no trailer -- and
	// ffprobe reported duration=N/A on a file that had been recording for
	// nearly two minutes. deploy/polyemesis.service promises the opposite in
	// as many words, and PLATFORMS.md files the truncation as Windows-only.
	//
	// An A/B against a private port isolates it to this and nothing else:
	// SIGTERM with the input still flowing exits in 0.105s and writes a
	// finalised file; SIGTERM with the input already silent is still alive
	// 15s later. The only variable is whether packets were arriving.
	//
	// So the publishers stay up while the engines come down, and each child
	// gets its SIGTERM on a feed that is still delivering. Once an engine
	// closes its own hub the deliveries become counted drops in Hub.fanout --
	// a write to a closed UDP socket, already handled there -- rather than
	// anything that can panic.
	//
	// Nothing new is accepted in that window: m.engines is emptied and
	// m.started cleared under this lock, so a publisher arriving mid-teardown
	// finds no target and is refused exactly as it would be at any other time.
	//
	// THE SAME INVARIANT HOLDS FOR RTMP, and for the same reason with one link
	// added. rtmpserver.Stop closes every subscriber connection, and those
	// subscribers ARE the engines' ingest children -- the FFmpeg reading
	// rtmp://127.0.0.1:1935/live/<token>. Stopping it first kills each child's
	// input before the child has been signalled, which is the "SIGTERM against
	// a source that has gone quiet" case measured above: 15s and still alive,
	// killed as a group, recording left with no trailer. So it comes down at
	// the bottom too.
	srt, rtmp, bonded := m.srt, m.rtmp, m.srtla
	m.srt, m.srtAddr = nil, ""
	m.rtmp, m.rtmpAddr = nil, ""
	m.srtla, m.srtlaAddr, m.srtlaUpstream = nil, "", ""
	engines := make([]*Engine, 0, len(m.engines))
	for _, eng := range m.engines {
		engines = append(engines, eng)
		m.markStopping(eng)
	}
	m.engines = map[int64]*Engine{}
	m.started = false
	stopHost := m.hostStop
	m.hostStop = nil
	m.mu.Unlock()

	// Nil when Stop is reached without a Start, which several tests do.
	if stopHost != nil {
		stopHost()
	}

	// CONCURRENTLY, AND THAT IS THE POINT OF THE SHARED DEADLINE.
	//
	// This loop used to be serial with a 30-second budget inside each
	// Engine.Stop, so two programmes could spend a minute here on their own,
	// under a TimeoutStopSec of 45. Sharing one context and stopping in
	// sequence would only move the problem: the first wedged engine would
	// spend the whole budget and the second would get none, so its recording
	// would be the one truncated. Concurrent stops give every engine the same
	// remaining time.
	//
	// They are independent by construction -- separate children, ports and
	// hubs, and the publishers that feed them all stay up until the bottom of
	// this function -- so there is no ordering between them to preserve.
	var wg sync.WaitGroup
	for _, eng := range engines {
		wg.Add(1)
		go func(eng *Engine) {
			defer wg.Done()
			defer m.finishStopping(eng)
			eng.StopWithin(ctx)
		}(eng)
	}
	wg.Wait()

	// After the engines, so the children finalised against a live feed; and
	// the bonding receiver before the SRT listener it feeds.
	if bonded != nil {
		bonded.Stop()
	}
	if srt != nil {
		srt.Stop()
	}
	if rtmp != nil {
		rtmp.Stop()
	}
}

// Engine returns the engine for one source, or nil.
func (m *Manager) Engine(id int64) *Engine {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.engines[id]
}

// DestinationStatuses is every programme's destinations, each compiled by the
// engine that OWNS it.
//
// Engine.Status() is deliberately scoped to its own source: it reads
// ListDestinationsBySource and compiles each row against that engine's measured
// layout, so a destination is never described using another programme's track
// count (#515). That is right for the engine and wrong for every caller that
// wants the whole install -- the dashboard's grouped destination list, the
// Prometheus scrape, and the status pushed over the WebSocket all describe the
// BOX, not one programme.
//
// Before #515 those callers were served by accident: s.eng() is
// mgr.Default(), and the default engine's status happened to carry every row on
// the machine because the read was unscoped. Fixing the engine removed the
// leak they were relying on, and a multi-source install lost destinations from
// the dashboard and from metrics -- silently, since a missing series looks
// exactly like a destination nobody configured.
//
// Concatenating per-engine results keeps both properties: every destination
// appears, and each is still described by its own programme.
//
// AND THEN THE ROWS NO ENGINE SPEAKS FOR (#540). Sync logs and carries on when
// engine.New or Engine.Start fails for one source, so that source's rows stay
// in the database with nothing to report them: the concatenation above walks
// REGISTERED engines only, and those destinations vanished from the dashboard,
// from the WebSocket push and from the scrape while GET /destinations -- which
// is store-backed -- went on listing them. Two screens disagreeing, and the
// disappearance looks exactly like a destination nobody configured.
//
// That is a surface #515 opened rather than an old defect: before the scoping
// fix, the default engine's unscoped ListDestinations carried every row on the
// machine, so an engineless source's destinations WERE shown -- described with
// another programme's track layout, but shown. Removing the leak removed the
// only thing reporting them.
//
// They come back with the reason attached rather than as a silent zero, which
// is the difference between "this destination is down" and "this destination is
// not being looked at".
func (m *Manager) DestinationStatuses() []DestStatus {
	out := []DestStatus{}
	seen := map[int64]bool{}
	for _, e := range m.Engines() {
		for _, ds := range e.Status().Destinations {
			seen[ds.ID] = true
			out = append(out, ds)
		}
	}

	rows, err := m.store.ListDestinations()
	if err != nil {
		// The engines' answer is still worth returning. Losing it as well
		// because the sweep for orphans could not read the table would turn a
		// partial list into an empty one.
		m.log.Warn("cannot list destinations to check for programmes with no engine", "err", err)
		return out
	}
	for _, row := range rows {
		if seen[row.ID] {
			continue
		}
		out = append(out, DestStatus{
			ID: row.ID, Name: row.Name, Kind: row.Kind,
			Platform: row.Platform, Enabled: row.Enabled,
			RenditionID: row.RenditionID,
			SourceID:    row.SourceID,
			// Error, not Warnings: nothing about this destination is running or
			// can be made to run, and the card's amber triangle would read as
			// "delivering with a caveat". The sentence names the cause, because
			// the operator's own view of it -- GET /sources reporting
			// Running:false -- is on a different page.
			Error: "this destination's programme has no running engine, so nothing is " +
				"publishing it and its routing has not been compiled. See the Sources page.",
		})
	}
	return out
}

// RetiredAlertStats is the alert delivery counts of programmes that have
// been deleted since the process started.
//
// The install's totals -- the automation page, and
// polyemesis_alert_deliveries_total on the scrape -- are a sum over the
// engines that exist. Without this, deleting a programme took its share out
// of the sum: the counter FELL without reaching zero, and Prometheus reads any
// fall as a counter reset and counts everything that remains as new increase,
// so `increase(...{result="failed"}[30m]) > 0` fired for failures that had
// already been counted. Adding the deleted engines back in keeps the totals
// monotonic for the life of the process, which is what a counter promises.
//
// Only the cumulative counters and LastSent. Pending is a gauge, and a
// deleted programme has nothing pending.
func (m *Manager) RetiredAlertStats() alerts.Stats {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.retiredAlerts
	for n := range m.retiring {
		addAlertCounters(&out, n.Stats())
	}
	return out
}

// retireAlerts folds a stopped engine's final counts into the retired total.
func (m *Manager) retireAlerts(n *alerts.Notifier) {
	if n == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.retiring[n]; !ok {
		return
	}
	delete(m.retiring, n)
	addAlertCounters(&m.retiredAlerts, n.Stats())
}

// addAlertCounters adds st's cumulative counters into dst.
func addAlertCounters(dst *alerts.Stats, st alerts.Stats) {
	dst.Queued += st.Queued
	dst.Dropped += st.Dropped
	dst.Coalesced += st.Coalesced
	dst.Sent += st.Sent
	dst.Failed += st.Failed
	dst.Retries += st.Retries
	dst.Deferred += st.Deferred
	if st.LastSent.After(dst.LastSent) {
		dst.LastSent = st.LastSent
	}
}

// Engines returns every running engine in source display order.
func (m *Manager) Engines() []*Engine {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Engine, 0, len(m.engines))
	for _, id := range m.order {
		if eng, ok := m.engines[id]; ok {
			out = append(out, eng)
		}
	}
	// Anything started but not yet in order (a source added between a Sync and
	// a list) still has to appear, or it is invisible until the next reconcile.
	for id, eng := range m.engines {
		found := false
		for _, known := range m.order {
			if known == id {
				found = true
				break
			}
		}
		if !found {
			out = append(out, eng)
		}
	}
	return out
}

// Default is the engine an unscoped API call operates on: the first source in
// display order.
//
// Every endpoint that predates sources routes here, which is what lets the
// existing API and UI keep working untouched while multi-source runs
// underneath. It returns nil when nothing is running, and callers must say so
// rather than dereference it.
func (m *Manager) Default() *Engine {
	if engines := m.Engines(); len(engines) > 0 {
		return engines[0]
	}
	return nil
}

// SetTranscriber applies speech transcription to every engine, now and to any
// engine created later.
func (m *Manager) SetTranscriber(w *transcribe.Tools, modelsDir string, nice func(name string, args []string) (string, []string)) {
	m.saveEngineSetting(func(s *engineSettings) {
		s.tw, s.modelsDir, s.nice = w, modelsDir, nice
	})
}

// LastReload is what each engine's most recent reconcile did, in display order.
//
// One report per engine rather than a merged list: a settings save is
// install-wide, and an operator with three programmes needs to know which one
// lost a destination.
func (m *Manager) LastReload() []ReloadReport {
	engines := m.Engines()
	out := make([]ReloadReport, 0, len(engines))
	for _, eng := range engines {
		out = append(out, eng.LastReload())
	}
	return out
}

// SetHooks attaches the shared lifecycle-hook dispatcher to every engine, now
// and to any created later.
func (m *Manager) SetHooks(d *hooks.Dispatcher) {
	m.saveEngineSetting(func(s *engineSettings) { s.hooks = d })
}

// SetFacebookCaptions opens the provisional facebook_sei caption path on every
// engine, now and for any created later, through the same one path as SetHooks.
func (m *Manager) SetFacebookCaptions(open bool) {
	m.saveEngineSetting(func(s *engineSettings) { s.facebookCaptions = open })
}

// SetStream attaches the real-time events hub to every engine, now and to any
// created later, through the same one path as SetHooks.
func (m *Manager) SetStream(h *eventstream.Hub) {
	m.saveEngineSetting(func(s *engineSettings) { s.stream = h })
}

// SetIngestLossHandler installs what every engine calls when its programme's
// ingest has stayed lost for the auto-stop wait, now and for any engine created
// later, through the same one path as SetStream.
func (m *Manager) SetIngestLossHandler(h IngestLossHandler) {
	m.saveEngineSetting(func(s *engineSettings) { s.ingestLoss = h })
}

// SetStartPrep installs a function the scheduler's actuator calls ONCE with
// every destination id a start schedule is about to switch on, before the first
// enable flag is written. The API uses it to renew Facebook live-video keys,
// which the engine has no token to do; it does them concurrently under one
// shared deadline so a slow platform cannot stall the rest of the sweep. The
// returned release is called after the last flag is written (it frees whatever
// the function held to keep a second start out). It cannot fail the start.
// Nil clears it.
func (m *Manager) SetStartPrep(f func(ids []int64) (release func())) {
	if f == nil {
		m.startPrep.Store(nil)
		return
	}
	m.startPrep.Store(&f)
}

// DestinationInUse reports whether any engine is carrying the destination in a
// way a new start must not disturb. See Engine.DestinationInUse.
func (m *Manager) DestinationInUse(id int64) bool {
	for _, e := range m.Engines() {
		if e.DestinationInUse(id) {
			return true
		}
	}
	return false
}

// SetLifecycle attaches the broadcast-lifecycle coordinator to every engine, now
// and to any created later. There is no separate Sync half to remember any more:
// both reach the engines through applyEngineSettings.
func (m *Manager) SetLifecycle(o LifecycleObserver) {
	m.saveEngineSetting(func(s *engineSettings) { s.lifecycle = o })
}

// SetKeyChecker attaches the stream-key cross-check to every engine, now and to
// any created later, through the same one path as SetLifecycle.
func (m *Manager) SetKeyChecker(k KeyChecker) {
	m.saveEngineSetting(func(s *engineSettings) { s.keyChecker = k })
}

// SetAccountHealth attaches the connected-account health reader behind
// DestStatus.AccountHealth to every engine, now and to any created later.
func (m *Manager) SetAccountHealth(r AccountHealthReader) {
	m.saveEngineSetting(func(s *engineSettings) { s.accountHealth = r })
}

// SetPlatformHealth attaches the platform stream-health reader behind
// DestStatus.PlatformHealth to every engine, now and to any created later.
func (m *Manager) SetPlatformHealth(c PlatformHealthChecker) {
	m.saveEngineSetting(func(s *engineSettings) { s.platHealth = c })
}

// SetAlertRetry applies the alert delivery budget to every engine, now and to
// any engine created later.
//
// Remembered rather than applied once, for the same reason SetTranscriber is:
// engines are created and destroyed as sources come and go, so a value pushed
// only into the engines running at save time is silently lost the moment an
// operator adds a source. That failure is invisible -- the new source's alerts
// simply chase a dead endpoint for a different length of time than every other
// source's -- which makes it exactly the kind worth designing out. See
// engineSettings for the device that now covers all four of them at once.
//
// A non-positive budget is refused here rather than stored, because zero means
// the operator never chose one and an engine left at the alerts package default
// is right; storing it would clamp every engine to something no engine is
// actually using.
func (m *Manager) SetAlertRetry(attempts int) {
	if attempts <= 0 {
		return
	}
	m.saveEngineSetting(func(s *engineSettings) { s.alertAttempts = attempts })
}

// IngestLive reports whether ANY programme is receiving.
//
// Any rather than all, because this gates the post-production governor's
// yield-to-stream behaviour: one live programme is reason enough to keep heavy
// background work off the CPU, and waiting for every source to go live would
// mean an install with two sources never yields at all.
func (m *Manager) IngestLive() bool {
	for _, eng := range m.Engines() {
		if eng.IngestLive() {
			return true
		}
	}
	return false
}

// RecorderRunning reports whether ANY programme has a recorder child alive.
//
// Any, because every programme's recorder writes into the one recordings
// directory. A segment's name now says whose it is (rec-s<id>-...), but the
// untagged rec-YYYYMMDD-HHMMSS.mkv an earlier release wrote does not, so the
// guard stays install-wide: a segment is only safe to unlink when no recorder
// on the box could hold it.
//
// That includes an engine already taken out of the map but still stopping
// (a deleted source, or the install shutting down): its recorder is
// finalising the segment it was writing until Stop returns.
//
// Both sets are read first and released, so no engine's lock is ever taken
// under m.mu.
func (m *Manager) RecorderRunning() bool {
	engines := m.Engines()
	m.mu.RLock()
	stopping := make(map[*Engine]bool, len(m.stopping))
	for eng, done := range m.stopping {
		stopping[eng] = done
	}
	m.mu.RUnlock()
	for _, eng := range engines {
		if eng.RecorderRunning() {
			return true
		}
	}
	running := false
	for eng, done := range stopping {
		if eng.RecorderRunning() {
			running = true
		} else if done {
			m.forgetStopped(eng)
		}
	}
	return running
}

// markStopping records eng as being stopped outside the map. Called under mu.
func (m *Manager) markStopping(eng *Engine) {
	if m.stopping == nil {
		m.stopping = map[*Engine]bool{}
	}
	m.stopping[eng] = false
}

// stopEngine stops eng and records that its Stop has returned, even through
// a panic, then drops the entry if eng has no recorder left. One a concurrent
// stop still holds is dropped later, by RecorderRunning or Sync's prune: see
// the stopping field.
func (m *Manager) stopEngine(eng *Engine) {
	defer m.finishStopping(eng)
	eng.Stop()
}

// finishStopping records that eng's Stop has returned and drops the entry at
// once if eng has no recorder left. eng's lock is taken with m.mu released.
func (m *Manager) finishStopping(eng *Engine) {
	m.doneStopping(eng)
	if !eng.RecorderRunning() {
		m.forgetStopped(eng)
	}
}

// pruneStopping drops every stopped engine that no longer reports a recorder.
func (m *Manager) pruneStopping() {
	m.mu.RLock()
	var done []*Engine
	for eng, stopped := range m.stopping {
		if stopped {
			done = append(done, eng)
		}
	}
	m.mu.RUnlock()
	for _, eng := range done {
		if !eng.RecorderRunning() {
			m.forgetStopped(eng)
		}
	}
}

// doneStopping records that eng's Stop has returned.
func (m *Manager) doneStopping(eng *Engine) {
	m.mu.Lock()
	if _, ok := m.stopping[eng]; ok {
		m.stopping[eng] = true
	}
	m.mu.Unlock()
}

// forgetStopped drops eng once it has stopped and no recorder of its is left.
func (m *Manager) forgetStopped(eng *Engine) {
	m.mu.Lock()
	if m.stopping[eng] {
		delete(m.stopping, eng)
	}
	m.mu.Unlock()
}

// GPUBusy reports whether any programme is using the GPU.
func (m *Manager) GPUBusy() bool {
	for _, eng := range m.Engines() {
		if eng.GPUBusy() {
			return true
		}
	}
	return false
}

// ListenerBound reports whether the one-port listener for a protocol is
// actually bound.
//
// Distinct from the setting: a listener whose port was already taken leaves the
// setting on while enforcing nothing, and the UI has to be able to tell those
// apart before it tells anyone their token protects an ingest.
//
// It takes the mode rather than answering for "the" listener because there are
// two now, and they fail independently -- 1935 being held by something else
// says nothing about 6000. A caller that did not have to name a protocol would
// get one listener's answer for the other's question.
func (m *Manager) ListenerBound(mode db.IngestMode) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	switch mode {
	case db.IngestSRT:
		return m.srt != nil
	case db.IngestRTMP:
		return m.rtmp != nil
	default:
		// Pull dials out and unset has nothing to bind. Neither has a listener
		// to be enforced by, and saying "yes" would tell an operator a token
		// gates an ingest that no publisher ever reaches.
		return false
	}
}

// ListenerHealth describes HOW WELL a listener is bound, where ListenerBound
// answers only whether it is.
//
// The two are separate because the boolean cannot be fixed without lying. A
// wildcard SRT listener binds one socket per address family and survives one of
// them failing on purpose -- see srtserver.Start -- so "bound" is true for a
// listener serving half the encoders pointed at it. Making ListenerBound answer
// false there would report a working IPv4 ingest as absent, which is worse.
// This reports the third state that actually exists.
type ListenerHealth struct {
	// State is "ok", "degraded", or "" when there is no listener at all. The
	// vocabulary is internal/chat's, deliberately: the UI already knows how to
	// render a degraded badge with a detail beside it, and a second set of
	// words for the same idea would be two things to keep in step.
	State string `json:"state,omitempty"`
	// Detail is why, in the operator's language, and is always set when State
	// is degraded. A bare "degraded" tells nobody what to do.
	Detail string `json:"detail,omitempty"`
}

// Degraded state values, matching internal/chat's State vocabulary.
const (
	listenerOK       = "ok"
	listenerDegraded = "degraded"
)

// ListenerHealth reports how completely the listener for a mode came up.
func (m *Manager) ListenerHealth(mode db.IngestMode) ListenerHealth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	switch mode {
	case db.IngestSRT:
		if m.srt == nil {
			return ListenerHealth{}
		}
		return listenerHealthFor(m.srt.Report())
	case db.IngestRTMP:
		if m.rtmp == nil {
			return ListenerHealth{}
		}
		// RTMP has no half-bound state to report: it is a single TCP listener,
		// so it either came up or it did not, and "did not" is already the nil
		// above. Re-checked against rtmpserver.Start rather than assumed.
		return ListenerHealth{State: listenerOK}
	default:
		return ListenerHealth{}
	}
}

// listenerHealthFor turns a bind report into what the source card shows.
//
// A free function over the report, rather than the body of the switch above,
// because the interesting cases cannot be staged as real listeners. A test can
// occupy the IPv6 wildcard on a port and produce a genuine EADDRINUSE -- the
// api and srtserver suites both do -- but there is no way to make a CI runner
// that HAS IPv6 pretend it does not, and that absent-family case is the whole
// of #105's badge ruling. Separating the decision from the socket is what lets
// it be asserted at all. The wiring above it stays covered end to end by
// TestDegradedSRTListenerIsReportedOnTheSourceCard.
//
// ACTIONABLE RATHER THAN DEGRADED, and that is the ruling. Degraded answers
// "did every requested address bind", which is the right question for the log
// line and the wrong one for a badge. A wildcard expands to 0.0.0.0 AND [::],
// so on an IPv4-only host -- a container with IPv6 off, a completely ordinary
// way to run this -- Degraded is permanently true and there is nothing whatever
// to fix. The UI badges on this field, so such a host wore an orange "Partly
// bound" for its entire life. A warning that is always on is a warning nobody
// reads, and the cost of that lands on the one occasion it means something: the
// port held by another process, a permission denied.
//
// So: ok when every family that failed is a family this machine does not have,
// degraded when even one of them is present and refused the bind anyway. The
// errno already carried that distinction and nothing read it.
//
// The ERROR LOG in srtserver.Start is unchanged, on purpose and by ruling. It
// is read by somebody working out why an encoder will not connect, and for them
// "there is no IPv6 on this host" is the answer rather than the noise. The
// badge and the log line are for two different people at two different moments.
func listenerHealthFor(rep srtserver.BindReport) ListenerHealth {
	if !rep.Actionable() {
		return ListenerHealth{State: listenerOK}
	}
	// The first ACTIONABLE failure, not simply the first. In a mixed report --
	// [::] unavailable and 0.0.0.0 already in use -- naming Failed[0] would put
	// "address family not supported" in front of the operator while the thing
	// they can actually fix went unmentioned.
	f := rep.Failed[0]
	for _, cand := range rep.Failed {
		if !cand.Unavailable {
			f = cand
			break
		}
	}
	return ListenerHealth{
		State: listenerDegraded,
		Detail: fmt.Sprintf(
			"listening on %s but not %s (%s); encoders reaching this server over that address family will not connect",
			strings.Join(rep.Bound, ", "), f.Addr, f.Err),
	}
}
