// Package recording owns the recordings directory: indexing the segments the
// recorder writes, and enforcing the retention policy.
//
// The recorder process itself is owned by the engine. This package is the
// bookkeeping around it, kept separate because retention deletes files and
// that deserves its own small, auditable surface.
package recording

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/freedisk"
	"github.com/rainmanjam/polyemesis/internal/media"
	"github.com/rainmanjam/polyemesis/internal/recording/segname"
)

// Manager scans and prunes the recordings directory.
type Manager struct {
	log   *slog.Logger
	store *db.DB
	dir   string
	// ffprobe measures finished segments. Empty means "not wired up": the
	// index still works, it just carries no duration or track count.
	ffprobe string
	// onChange is called after any scan or sweep that altered the index, so
	// the UI can refresh without polling.
	onChange func()
	// onStorage is called when the free-space floor halts or resumes
	// recording, so the owner of the recorder process can act on it.
	onStorage func(StorageState)
	// freeSpace is freedisk.Space in production; tests substitute a volume they can
	// fill on demand, which no real temp directory lets them do.
	freeSpace func(string) (uint64, uint64, error)
	// freeSpaceMu guards freeSpace once the sweep goroutine is running, which
	// is the only time SetFreeSpace is useful.
	freeSpaceMu sync.RWMutex
	// recorderRunning answers whether any recorder process is alive right now.
	// Nil means "not wired up", and Delete then falls back to recording.enabled.
	// See WithRecorderProbe.
	recorderRunning func() bool
	// writerProbe names the files running writers hold open. See SetWriterProbe.
	writerProbe atomic.Pointer[func() []string]

	storageMu sync.Mutex
	storage   StorageState

	// unprobeable remembers each segment ffprobe could not measure, by name,
	// with the size it had when it failed. See Scan.
	unprobeableMu sync.Mutex
	unprobeable   map[string]int64

	// deindexHeld is set while Scan is holding its de-index because the
	// directory listed no recordings; it makes the warning fire once per
	// episode rather than every 30 seconds.
	deindexHeld atomic.Bool

	// chatDone remembers each finished segment whose chat needs no more
	// attention -- saved already, or nothing to save -- so the scan does not
	// query the chat table for it every 30 s. See writeChatSidecars.
	chatMu   sync.Mutex
	chatDone map[string]time.Time
	// markerUnwritable is set when VolumeMarker could not be created, so
	// HoldForMissing falls back to the all-missing rule. See there.
	markerUnwritable atomic.Bool
}

// StorageState is the free-space guard's verdict on whether the volume can
// take more recording.
type StorageState struct {
	Halted bool `json:"halted"`
	// Reason is written for a human reading an error banner, not parsed.
	Reason string `json:"reason,omitempty"`
}

// Option configures a Manager at construction.
type Option func(*Manager)

// WithFFprobe supplies the ffprobe binary used to measure finished segments.
func WithFFprobe(bin string) Option {
	return func(m *Manager) { m.ffprobe = bin }
}

// WithStorageGuard registers the callback fired when the free-space floor
// halts recording, and again when recovered space lets it resume.
func WithStorageGuard(fn func(StorageState)) Option {
	return func(m *Manager) { m.onStorage = fn }
}

// WithRecorderProbe supplies the question Delete's live-segment guard really
// means to ask: is a recorder process alive, anywhere on the box, that could
// still hold one of the recorder's segments open?
//
// recording.enabled is not that question, and the gap is the free-space floor.
// When the volume drops below it the engine stops the recorder
// (reconcileRecorder, on RecordingAllowed) while recording.enabled stays true --
// so, read off the setting, the last segment stayed undeletable for up to one
// segment length plus two minutes, with a 409 blaming a recorder that no longer
// existed, at exactly the moment the operator was deleting to free the disk.
// The halt lives on each ENGINE's own manager, not on the shared one that
// answers the API's deletes, so this manager cannot read it off itself either.
// The owner of the recorder processes can, and this is how it says so.
func WithRecorderProbe(fn func() bool) Option {
	return func(m *Manager) { m.recorderRunning = fn }
}

// RecorderProbed reports whether a recorder probe is wired. Exported for the
// engine's wiring test, for the same reason as StorageGuarded: a missing probe
// is silent, and the only symptom is the false 409 it exists to prevent.
func (m *Manager) RecorderProbed() bool { return m.recorderRunning != nil }

func New(log *slog.Logger, store *db.DB, dir string, onChange func(), opts ...Option) *Manager {
	m := &Manager{log: log, store: store, dir: dir, onChange: onChange, freeSpace: freedisk.Space}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

func (m *Manager) Dir() string { return m.dir }

// VolumeMarker is the file that proves the recordings directory is the volume
// the index was built on (poka-yoke audit 2026-11-04, the audit's sentinel).
const VolumeMarker = ".polyemesis-volume"

// HoldForMissing reports whether rows for missing files must be KEPT because
// the directory may not be the right volume.
//
// The marker is written whenever the directory provably holds the index's
// files -- something is indexed and every indexed file is present -- so it is
// on the real volume and absent from an empty mountpoint. Then:
//   - marker present: the volume is the one indexed; missing files are gone.
//   - marker absent: hold. This is a mountpoint without its volume, even when
//     a live recorder has written a new segment into it.
//   - marker cannot be written (a read-only volume): fall back to the
//     weaker rule, holding only when every indexed file is missing at once.
//
// Called by Scan for the index and by internal/offload for its ledger, so one
// rule decides "is this the volume" for both.
func (m *Manager) HoldForMissing(missing, total int) bool {
	marker := filepath.Join(m.dir, VolumeMarker)
	if missing == 0 {
		// The directory holds every indexed file: it is the right volume, so
		// mark it. ONLY WITH SOMETHING INDEXED: "nothing indexed, nothing
		// missing" proves nothing, and the offload pass asks exactly that on
		// every tick with an empty ledger -- so it would write the marker into
		// a bare mountpoint and license the next Scan to de-index the archive.
		if total == 0 {
			return false
		}
		if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
			if os.WriteFile(marker, []byte("polyemesis recordings volume; do not delete\n"), 0o644) != nil {
				m.markerUnwritable.Store(true)
			} else {
				m.markerUnwritable.Store(false)
			}
		}
		return false
	}
	if _, err := os.Stat(marker); err == nil {
		return false
	}
	if m.markerUnwritable.Load() {
		return missing == total
	}
	return true
}

// Run scans and sweeps on an interval until ctx is cancelled.
func (m *Manager) Run(ctx context.Context, settings func() db.RecordingSettings) {
	// Once at startup so a restart immediately reflects whatever is on disk,
	// including segments written by a previous run that crashed.
	m.ScanAndSweep(settings())

	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.ScanAndSweep(settings())
		}
	}
}

// ScanAndSweep reconciles the index with the filesystem, then applies the
// retention policy.
func (m *Manager) ScanAndSweep(s db.RecordingSettings) {
	changed, err := m.Scan()
	if err != nil {
		m.log.Warn("recording scan failed", "err", err)
	}
	swept, err := m.Sweep(s)
	if err != nil {
		m.log.Warn("recording retention sweep failed", "err", err)
	}
	// Stems follow their masters, so this runs after the sweep that decided
	// which masters survived. Without it they accumulate forever: the index
	// only ever holds video containers, so a stem is never scanned and would
	// never be a candidate for any retention rule.
	stemsSwept, err := m.SweepStems()
	if err != nil {
		m.log.Warn("stem retention sweep failed", "err", err)
	}
	// Proxies and thumbnails follow their masters for exactly the reason stems
	// do: they live under a subdirectory the index never scans, so nothing else
	// would ever consider them for retention.
	derivedSwept := m.sweepDerived()
	// A finished segment's chat is saved beside it, before the purge takes it.
	chatSaved := m.writeChatSidecars()
	// Sessions are derived from the index, so they are refreshed after
	// everything that could have changed it — a first measurement or a swept
	// member both move a session's span.
	grouped := m.groupSessions(s)
	// After the sweep, not before: retention may have just freed enough room
	// to lift a halt, and waiting another tick to notice would cost a whole
	// segment of footage.
	guarded := m.CheckFreeSpace(s)
	if (changed || swept || stemsSwept || derivedSwept || chatSaved || grouped || guarded) && m.onChange != nil {
		m.onChange()
	}
}

// bytesPerGB is the binary gigabyte the size settings are expressed in.
const bytesPerGB = 1024 * 1024 * 1024

// SetFreeSpace replaces how this manager measures its volume. nil restores the
// real measurement.
//
// It exists for the one caller that cannot reach the unexported field: a test
// in another package that needs ONE programme's volume to read full while its
// sibling's does not. Setting a floor in the stored settings cannot do that --
// the floor is install-wide -- and halting by hand loses to the engine's
// startup sweep, which re-reads the real disk and lifts the halt. A reading
// installed here is what every sweep, at startup or on the 30s tick, sees.
func (m *Manager) SetFreeSpace(fn func(path string) (free, total uint64, err error)) {
	if fn == nil {
		fn = freedisk.Space
	}
	m.freeSpaceMu.Lock()
	m.freeSpace = fn
	m.freeSpaceMu.Unlock()
}

func (m *Manager) measureFree() (free, total uint64, err error) {
	m.freeSpaceMu.RLock()
	fn := m.freeSpace
	m.freeSpaceMu.RUnlock()
	return fn(m.dir)
}

// CheckFreeSpace applies the free-space floor and reports whether the halt
// state changed. One statfs, so it is cheap enough for the sweep tick.
//
// A recorder left running until writes fail does not fail alone: it takes the
// database, the HLS preview and anything else on the volume with it. Stopping
// early is the only outcome where the operator still has a working box.
func (m *Manager) CheckFreeSpace(s db.RecordingSettings) bool {
	if s.MinFreeGB <= 0 {
		return m.setStorage(StorageState{})
	}
	// Held across the whole check so SetFreeSpace cannot return while a check
	// that read the OLD volume is still deciding: it would land after the
	// caller's halt and lift it.
	m.freeSpaceMu.RLock()
	defer m.freeSpaceMu.RUnlock()
	free, total, err := m.freeSpace(m.dir)
	if err != nil {
		m.log.Warn("free-space check failed", "dir", m.dir, "err", err)
		return false
	}
	// Platforms without a statfs report zeroes rather than an error; halting
	// on that would disable recording everywhere it is unimplemented.
	if total == 0 {
		return false
	}

	floor := s.MinFreeGB * bytesPerGB
	// Resume with headroom. Resuming exactly at the floor would halt again on
	// the next tick, cycling the recorder every 30 seconds and shredding the
	// recording into unusable fragments.
	resume := floor * 1.25

	if m.Storage().Halted {
		if float64(free) < resume {
			return false
		}
		m.log.Info("free space recovered; recording may resume",
			"freeGb", float64(free)/bytesPerGB, "floorGb", s.MinFreeGB)
		return m.setStorage(StorageState{})
	}

	if float64(free) >= floor {
		return false
	}
	reason := fmt.Sprintf("recording halted: %.1f GB free on %s is below the %.1f GB floor",
		float64(free)/bytesPerGB, m.dir, s.MinFreeGB)
	m.log.Error("free space below floor; halting recording",
		"dir", m.dir, "freeGb", float64(free)/bytesPerGB, "floorGb", s.MinFreeGB)
	return m.setStorage(StorageState{Halted: true, Reason: reason})
}

// Storage reports the current verdict of the free-space guard.
func (m *Manager) Storage() StorageState {
	m.storageMu.Lock()
	defer m.storageMu.Unlock()
	return m.storage
}

// RecordingAllowed is what the owner of the recorder process consults before
// starting or keeping it alive.
func (m *Manager) RecordingAllowed() bool { return !m.Storage().Halted }

// StorageGuarded reports whether a storage guard is registered.
//
// Exported for one caller and that caller is a test, which is worth these
// words. The guard is a callback whose ABSENCE IS SILENT: drop
// WithStorageGuard from a construction site and nothing fails, nothing logs,
// and the only symptom arrives weeks later as a volume filled to the last byte
// by a recorder nobody stopped. The engine's own manager must carry one and
// the shared read-only instance must not, and the test that guards that
// pairing had no way to say so -- comparing the two pointers stays green with
// the option deleted.
func (m *Manager) StorageGuarded() bool { return m.onStorage != nil }

func (m *Manager) setStorage(st StorageState) bool {
	m.storageMu.Lock()
	if m.storage == st {
		m.storageMu.Unlock()
		return false
	}
	m.storage = st
	m.storageMu.Unlock()

	if m.onStorage != nil {
		m.onStorage(st)
	}
	return true
}

// scanBetweenReads runs, when set, between Scan's two snapshots -- the window
// in which another writer can add a file and its row. Nil outside tests; it
// pins the order of the reads rather than waiting for a loaded host to hit it.
var scanBetweenReads func()

// Scan indexes every .mkv in the recordings directory and drops index rows
// whose file has disappeared. Filesystem is the source of truth: a user who
// deletes a file by hand should not be left with a phantom row.
//
// Finished segments are also measured once, so the index can report how long
// each one runs and how many audio tracks it kept.
func (m *Manager) Scan() (bool, error) {
	// THE INDEX FIRST, THEN THE DIRECTORY. The loop at the bottom drops every
	// row whose file this listing did not see, so the two reads must be in the
	// order that makes "not on disk" true. Read the other way round, a segment
	// whose file and row both appeared between them -- another engine's
	// manager scanning this same directory, or anything else that indexes a
	// file it has just written -- was in the index but not in the listing,
	// and was de-indexed as "disappeared from disk" with its file sitting
	// there. The row came back on the next scan under a new id and unmeasured
	// (so the offloader skipped it), and the delete cascaded its session
	// membership, metadata and transcripts away. Index first, a row
	// that arrives late is simply not judged until the next scan, and a row
	// that was already there had its file there too.
	indexed, err := m.store.ListRecordings()
	if err != nil {
		return false, err
	}
	if scanBetweenReads != nil {
		scanBetweenReads()
	}
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}

	measured := map[string]bool{}
	for _, r := range indexed {
		measured[r.Filename] = r.DurationMS > 0
	}
	segments, onDisk := listSegments(entries)

	changed := false
	live := newestSegment(segments)
	upserted := 0
	for _, rec := range segments {
		if m.indexSegment(rec, live, measured) {
			changed = true
			upserted++
		}
	}

	m.unprobeableMu.Lock()
	for name := range m.unprobeable {
		if !onDisk[name] {
			delete(m.unprobeable, name)
		}
	}
	m.unprobeableMu.Unlock()

	if m.deindexMissing(indexed, onDisk, upserted) {
		changed = true
	}
	return changed, nil
}

// listSegments is the recordings in a directory listing, and the set of
// their names.
func listSegments(entries []os.DirEntry) ([]*db.Recording, map[string]bool) {
	onDisk := map[string]bool{}
	segments := make([]*db.Recording, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !isRecording(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		onDisk[e.Name()] = true

		// The recorder is still appending to the newest segment, so its size
		// changes on every scan; that is expected, not a reason to skip it.
		segments = append(segments, &db.Recording{
			Filename:  e.Name(),
			StartedAt: startTimeFromName(e.Name(), info.ModTime()),
			Bytes:     info.Size(),
		})
	}
	return segments, onDisk
}

// indexSegment measures rec if it is due a probe, attributes it to the
// programme that recorded it, and upserts it. It reports whether the row
// was written.
func (m *Manager) indexSegment(rec *db.Recording, live string, measured map[string]bool) bool {
	// Probing costs an ffprobe per file, so it happens once per segment,
	// and never on the one the recorder is still writing: its duration
	// would be wrong the moment it was recorded.
	if m.ffprobe != "" && rec.Filename != live && !measured[rec.Filename] &&
		!m.knownUnprobeable(rec) {
		m.probeSegment(rec)
	}
	// The programme that RECORDED the file, read from the name its
	// recorder gave it -- never the programme of the manager doing the
	// scan. Every engine's manager scans this one shared directory, and
	// while each stamped its own programme on every file it saw, the
	// upsert's "a non-null source_id wins" let each re-label the others'
	// recordings in turn: source 1's segment read 3, 1, 1, 3 as the scans
	// interleaved, and clipTracks named a clip's tracks after whichever
	// programme had scanned last. The filename is the one input every
	// scanner sees identically.
	//
	// A segment an earlier release wrote names no programme. It is left
	// nil, which the upsert treats as "no opinion": whatever attribution
	// the row already has stands, and none is invented.
	if id, ok := SourceFromName(rec.Filename); ok {
		rec.SourceID = &id
	}
	if err := m.store.UpsertRecording(rec); err != nil {
		m.log.Warn("index recording", "file", rec.Filename, "err", err)
		return false
	}
	return true
}

// probeSegment measures rec, remembering a file that has no duration to find.
func (m *Manager) probeSegment(rec *db.Recording) {
	switch err := m.measure(rec); {
	case err == nil:
		m.forgetUnprobeable(rec.Filename)
	case errors.Is(err, errNoDuration):
		m.noteUnprobeable(rec, err)
	default:
		// ffprobe timed out, could not be run, or failed in a way that
		// says nothing settled about the bytes. Not remembered: the
		// next scan asks again, as it always did.
		m.log.Warn("probe recording", "file", rec.Filename, "err", err)
	}
}

// deindexMissing drops the rows whose file this scan did not see, unless the
// directory is not confirmed as the indexed volume. It reports whether any
// row was dropped.
func (m *Manager) deindexMissing(indexed []db.Recording, onDisk map[string]bool, upserted int) bool {
	missing := 0
	for _, r := range indexed {
		if !onDisk[r.Filename] {
			missing++
		}
	}
	// A MISSING VOLUME IS NOT A CLEAN-UP. Every row dropped below cascades its
	// transcripts, highlights and session membership, and none of that comes
	// back when the files do. An unmounted volume (not mounted yet, or dropped
	// off the NAS) used to erase the whole archive's metadata in one scan. A
	// file count cannot tell: while a programme records, the recorder writes a
	// fresh segment into the bare mountpoint, so the listing is not empty and
	// every older row looked "deleted". See HoldForMissing.
	// total counts what this scan just indexed too: a scan that indexed files
	// it found here, with nothing previously indexed missing, has proven the
	// directory. Without that, a fresh index (read empty, before these
	// upserts) would never be marked, and a file removed before the next scan
	// would be held for good.
	if m.HoldForMissing(missing, len(indexed)+upserted) {
		if !m.deindexHeld.Swap(true) {
			m.log.Warn("recordings directory is not the volume the index was built on "+
				"(its "+VolumeMarker+" file is missing); not de-indexing. If the volume "+
				"is mounted and the files really are gone, run: touch "+
				filepath.Join(m.dir, VolumeMarker),
				"dir", m.dir, "indexed", len(indexed), "missing", missing)
		}
		return false
	}
	if m.deindexHeld.Swap(false) {
		m.log.Info("recordings volume confirmed; de-indexing resumed", "dir", m.dir)
	}

	changed := false
	for _, r := range indexed {
		if !onDisk[r.Filename] {
			if err := m.store.DeleteRecordingByFilename(r.Filename); err != nil {
				m.log.Warn("drop missing recording from index", "file", r.Filename, "err", err)
				continue
			}
			m.log.Info("recording disappeared from disk; removed from index", "file", r.Filename)
			changed = true
		}
	}
	return changed
}

// errNoDuration is the one probe failure that is a fact about the file rather
// than about this attempt: ffprobe ran to completion, exited 0, and found no
// duration in it. Only that outcome is remembered by noteUnprobeable. A
// timeout on a loaded host, an exec failure or a crash could go the other way
// on the next scan, and caching one would leave a good segment at 0 ms / 0
// tracks, with a WARN calling it unfinalised, until the process restarts.
var errNoDuration = errors.New("ffprobe reported no duration")

// knownUnprobeable reports that rec has already failed a probe, with
// errNoDuration, at its current size.
//
// Row 32. A segment the recorder never finalised -- a crash, a kill -9, a
// SIGKILL at the end of a stop's grace -- has no duration for ffprobe to find,
// and it never will, because nothing rewrites it. The only thing Scan used to
// remember about a file was "has a duration", so it probed that one again every
// 30s for the life of the process and logged the same WARN each time: noise
// that trains an operator to stop reading the log. Probing unchanged bytes
// cannot give a different answer, so the question is asked once per size. A
// file that changes -- remuxed by hand, or still being flushed -- is asked
// again.
func (m *Manager) knownUnprobeable(rec *db.Recording) bool {
	m.unprobeableMu.Lock()
	defer m.unprobeableMu.Unlock()
	size, ok := m.unprobeable[rec.Filename]
	return ok && size == rec.Bytes
}

// noteUnprobeable records a probe that found no duration (errNoDuration; Scan
// sends nothing else here) and says so ONCE, in words that name
// what it means -- an unfinalised file -- rather than only what ffprobe said.
func (m *Manager) noteUnprobeable(rec *db.Recording, err error) {
	m.unprobeableMu.Lock()
	if m.unprobeable == nil {
		m.unprobeable = map[string]int64{}
	}
	m.unprobeable[rec.Filename] = rec.Bytes
	m.unprobeableMu.Unlock()
	m.log.Warn("a finished recording segment could not be measured, most likely because it "+
		"was never finalised (the recorder was killed before writing its index). It is "+
		"indexed with no duration and will not be probed again unless the file changes; "+
		"remuxing it with ffmpeg -i <file> -c copy <new>.mkv usually recovers the footage",
		"file", rec.Filename, "bytes", rec.Bytes, "err", err)
}

func (m *Manager) forgetUnprobeable(name string) {
	m.unprobeableMu.Lock()
	delete(m.unprobeable, name)
	m.unprobeableMu.Unlock()
}

// newestSegment names the segment the recorder is presumably still appending
// to. Start time, not mtime: mtime on an older segment can be bumped by a
// filesystem touch, while the encoded start time cannot move.
func newestSegment(segments []*db.Recording) string {
	newest := ""
	var at time.Time
	for _, s := range segments {
		// Equal start times are broken by name so the choice is stable across
		// scans; without that, two same-second segments would take turns being
		// "live" and neither would ever be measured.
		if newest == "" || s.StartedAt.After(at) || (s.StartedAt.Equal(at) && s.Filename > newest) {
			newest, at = s.Filename, s.StartedAt
		}
	}
	return newest
}

// segmentProbe is the slice of ffprobe's JSON we need: overall duration and
// enough of each stream to count the audio ones.
type segmentProbe struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

// measure fills in DurationMS and Tracks by running ffprobe over the segment.
func (m *Manager) measure(rec *db.Recording) error {
	path, err := m.Resolve(rec.Filename)
	if err != nil {
		return err
	}
	// A segment is a local file, so ffprobe returns almost immediately; the
	// timeout only exists so a corrupt file cannot stall the scan loop.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	out, stderr, err := ffmpeg.Output(ctx, ffmpeg.Command{Name: m.ffprobe, Args: []string{
		"-hide_banner",
		"-loglevel", "error",
		"-print_format", "json",
		"-show_entries", "format=duration:stream=codec_type",
		path,
	}})
	if err != nil {
		if stderr = strings.TrimSpace(stderr); stderr != "" {
			return fmt.Errorf("ffprobe: %s", stderr)
		}
		return err
	}

	var p segmentProbe
	if err := json.Unmarshal(out, &p); err != nil {
		return fmt.Errorf("parse ffprobe output: %w", err)
	}
	secs, err := strconv.ParseFloat(p.Format.Duration, 64)
	if err != nil || secs <= 0 {
		return fmt.Errorf("%w for %s", errNoDuration, rec.Filename)
	}
	tracks := 0
	for _, s := range p.Streams {
		if s.CodecType == "audio" {
			tracks++
		}
	}
	rec.DurationMS = int64(secs * 1000)
	rec.Tracks = tracks
	return nil
}

// Sweep enforces the retention policy: age first, then total size, deleting
// oldest-first. Returns whether anything was deleted.
func (m *Manager) Sweep(s db.RecordingSettings) (bool, error) {
	recs, err := m.store.ListRecordings()
	if err != nil {
		return false, err
	}
	if len(recs) == 0 {
		return false, nil
	}

	// Oldest first: retention always sacrifices the oldest material.
	sort.Slice(recs, func(i, j int) bool { return recs[i].StartedAt.Before(recs[j].StartedAt) })

	deleted := false

	// #504: the age branch used to carry no protection for the segment the
	// recorder is still appending to, while the size branch four lines below
	// protected it only by array position ("the last element of recs"), a
	// heuristic that happened to work but never named what it was protecting.
	// Neither branch had a way to ask which file the recorder had open, so
	// both now derive the same identity from the index (latest start time)
	// through one shared helper, instead of one branch remembering a rule the
	// other never got.
	//
	// Plural since: one programme's recorder is not the only one writing into
	// this directory. See liveSegments.
	live := liveSegments(recs, liveWindow(s.SegmentSeconds), time.Now())
	// And #504's own floor on top of the window, kept because this is the
	// UNATTENDED path: it runs every 30 seconds with nobody watching, so a
	// recorder that has stalled without rolling over, or a clock that has just
	// been stepped, must not be able to age the open file out of the window and
	// have it silently unlinked. The delete button does not carry this floor --
	// a human naming one file that started days ago is owed the deletion, and
	// refusing it for ever is how an archive stops being manageable.
	live[newestSegmentName(recs)] = true
	// The window cannot see a file destination that has been writing for longer
	// than one segment. See writing.go.
	m.protectWritten(live, recs, time.Now())

	if s.MaxAgeHours > 0 {
		recs, deleted = m.sweepAge(recs, live, s.MaxAgeHours)
	}
	if s.MaxGB > 0 && m.sweepSize(recs, live, s.MaxGB) {
		deleted = true
	}

	return deleted, nil
}

// sweepAge deletes the recordings older than maxAgeHours, live segments
// excepted, and returns the ones that remain.
func (m *Manager) sweepAge(recs []db.Recording, live map[string]bool, maxAgeHours int) ([]db.Recording, bool) {
	deleted := false
	cutoff := time.Now().Add(-time.Duration(maxAgeHours) * time.Hour)
	remaining := recs[:0]
	for _, r := range recs {
		if !live[r.Filename] && r.StartedAt.Before(cutoff) {
			if m.delete(r, fmt.Sprintf("older than %dh", maxAgeHours)) {
				deleted = true
				continue
			}
		}
		remaining = append(remaining, r)
	}
	return remaining, deleted
}

// sweepSize deletes the oldest recordings, live segments excepted, until the
// recordings and their stems fit maxGB.
func (m *Manager) sweepSize(recs []db.Recording, live map[string]bool, maxGB float64) bool {
	deleted := false
	limit := int64(maxGB * 1024 * 1024 * 1024)
	var total int64
	for _, r := range recs {
		total += r.Bytes
	}
	// Stems are on the same volume and are not in the index, so a cap that
	// ignored them would be several times looser than the number the
	// operator typed. They are charged against the cap here and credited
	// back as their masters go, so the loop never deletes more footage than
	// the cap actually requires.
	stems, serr := m.stemSizes()
	if serr != nil {
		m.log.Warn("stem sizes unreadable; size cap covers masters only", "err", serr)
	}
	for _, st := range stems {
		total += st.bytes
	}
	// Never delete a live segment: see the #504 note above liveSegments.
	for i := 0; total > limit && i < len(recs); i++ {
		if live[recs[i].Filename] {
			continue
		}
		if !m.delete(recs[i], fmt.Sprintf("size cap %.1f GB exceeded", maxGB)) {
			continue
		}
		total -= recs[i].Bytes
		// SweepStems runs straight after this and orphans everything
		// starting before the oldest surviving master, so those bytes are
		// as good as freed already.
		if i+1 < len(recs) {
			total -= creditStems(stems, recs[i+1].StartedAt.Add(-stemSweepSlack))
		}
		deleted = true
	}
	return deleted
}

// liveSegmentSlack widens the live window past one nominal segment length.
//
// ffmpeg only cuts a segment on a keyframe, so a segment routinely outruns the
// segment_time it was asked for, and the start time this package works from is
// recovered from a filename with one-second resolution. A window of exactly one
// segment length would therefore expose a genuinely open file every time either
// of those slipped. Fixed rather than proportional because both causes are
// measured in seconds whatever the segment length is.
const liveSegmentSlack = 2 * time.Minute

// liveWindow is how long ago a segment can have started and still be one a
// recorder is holding open.
//
// A recorder rolls over every segmentSeconds, so every file a RECORDER has open
// started within one segment length of now, whatever the index says and however
// many recorders there are. A file destination does not roll over, so this says
// nothing about its output; see writing.go.
//
// A zero length is not a licence to protect nothing: it means the caller passed
// a settings struct that never went through the store (Validate refuses
// anything outside 10s-24h), and the safe reading of "unknown" is the length
// this install ships with.
func liveWindow(segmentSeconds int) time.Duration {
	if segmentSeconds <= 0 {
		segmentSeconds = db.DefaultSettings().Recording.SegmentSeconds
	}
	return time.Duration(segmentSeconds)*time.Second + liveSegmentSlack
}

// segmentSeconds is the configured segment length, for the deletion paths that
// are not handed a settings struct.
//
// Sweep receives one; Delete is an HTTP handler and does not, and reading the
// store here rather than widening Manager's constructor keeps the guard's
// input identical on both paths. An unreadable settings row falls through to
// liveWindow's default, which protects MORE rather than less -- the direction
// where the cost is a delete the operator has to retry after a rollover
// instead of footage that no longer exists.
//
// The second result is whether recording is switched on, and an unreadable row
// answers true for the same reason: see Delete for what it lifts.
func (m *Manager) segmentSeconds() (int, bool) {
	s, err := m.store.GetSettings()
	if err != nil {
		m.log.Warn("recording settings unreadable; live-segment guard assumes the default segment length", "err", err)
		return 0, true
	}
	return s.Recording.SegmentSeconds, s.Recording.Enabled
}

// destinationOutput names the file destination, if any, that can be writing
// name: its own URL, or the stem-TIMESTAMP rollover ResolveForWrite picks when
// that path is taken. Every destination is considered, enabled or not, running
// or not -- this answers "could a live process hold this open", and a false
// yes costs a retry where a false no costs footage.
func (m *Manager) destinationOutput(name string) (string, error) {
	dests, err := m.store.ListDestinations()
	if err != nil {
		return "", err
	}
	for _, d := range dests {
		// A URL with a separator in it cannot resolve into this directory at
		// all (Resolve refuses it), and a network URL always has one.
		if d.URL == "" || strings.ContainsAny(d.URL, `/\`) {
			continue
		}
		ext := filepath.Ext(d.URL)
		stem := strings.TrimSuffix(d.URL, ext)
		if name == d.URL || (strings.HasPrefix(name, stem+"-") && strings.HasSuffix(name, ext)) {
			return d.Name, nil
		}
	}
	return "", nil
}

// liveSegments names every recording no deletion path may touch: the ones a
// recorder is still appending to.
//
// The predecessor of this function returned ONE filename, the latest start
// time, and one was the wrong count. Every programme runs its own recorder and
// they all write into the same recordings directory (config.RecordingsDir is
// install-wide), so an install with two programmes was measured holding eight
// .mkv files open at once while this named a single one of them -- leaving the
// size branch of Sweep free to unlink the other seven out from under the
// processes writing them. An unlinked open file keeps consuming the disk while
// vanishing from Usage(), which is index-derived, so the operator loses the
// tail of a live archive and the space it was costing does not come back.
//
// Keyed on the window rather than on a row's source_id even though the
// filename now carries the programme: a segment written by an earlier release
// has none, and grouping by programme would protect one segment per programme --
// the same undercount in a costume. It also assumes one recorder per programme,
// which nothing enforces. Start time is the property the recorder actually
// determines.
//
// Measured against NOW rather than against the newest row in the index. The
// index-relative version reads as the more conservative of the two and is
// really a trap: on an install that stopped recording last week, the newest row
// is always inside a window measured from itself, so the last segment of every
// finished session becomes permanently undeletable and the operator has no way
// to reclaim the space. The clock is also simply the more accurate question --
// whether a recorder is writing right now has nothing to do with when the rows
// beside it were written.
//
// This remains an inference from the index rather than a query of the
// recorder's open file handles. The window is what makes the inference safe for
// the recorder -- it can protect a segment that has just been closed, which
// costs one segment of retention headroom, and it cannot miss one of the
// recorder's that is open. It does miss a file destination that has been writing
// for longer than a segment; writing.go covers that.
func liveSegments(recs []db.Recording, window time.Duration, now time.Time) map[string]bool {
	cutoff := now.Add(-window)
	live := map[string]bool{}
	for _, r := range recs {
		if !r.StartedAt.Before(cutoff) {
			live[r.Filename] = true
		}
	}
	return live
}

// LiveSet names the segments a recorder may still be writing: every segment
// that started within one segment length plus slack, and the newest one
// unconditionally. It is the index-only half of what Sweep protects with;
// offload uses Manager.LiveSet, which adds the files still being written.
func LiveSet(recs []db.Recording, segmentSeconds int, now time.Time) map[string]bool {
	live := liveSegments(recs, liveWindow(segmentSeconds), now)
	if n := newestSegmentName(recs); n != "" {
		live[n] = true
	}
	return live
}

// newestSegmentName is the last segment by start time, which Sweep protects
// unconditionally.
func newestSegmentName(recs []db.Recording) string {
	name := ""
	var at time.Time
	for _, r := range recs {
		// Equal start times broken by name, so the choice is stable across
		// sweeps rather than following slice order.
		if name == "" || r.StartedAt.After(at) || (r.StartedAt.Equal(at) && r.Filename > name) {
			name, at = r.Filename, r.StartedAt
		}
	}
	return name
}

// stemSize is one stem file as the size cap sees it: when its master started,
// and what it costs.
type stemSize struct {
	start time.Time
	bytes int64
}

// stemSizes lists every stem on disk, oldest first. Anything this build does
// not recognise as a stem is skipped, so a stray file in the directory is never
// charged against the cap and never deleted on its account.
func (m *Manager) stemSizes() ([]stemSize, error) {
	entries, err := os.ReadDir(m.StemsDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]stemSize, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		start, _, ok := ParseStemFilename(e.Name())
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, stemSize{start: start, bytes: info.Size()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].start.Before(out[j].start) })
	return out, nil
}

// creditStems returns the bytes of every stem starting before cutoff, zeroing
// each as it goes so a second call with a later cutoff cannot count it twice.
func creditStems(stems []stemSize, cutoff time.Time) int64 {
	var freed int64
	for i := range stems {
		if !stems[i].start.Before(cutoff) {
			break
		}
		freed += stems[i].bytes
		stems[i].bytes = 0
	}
	return freed
}

func (m *Manager) delete(r db.Recording, reason string) bool {
	path, err := m.Resolve(r.Filename)
	if err != nil {
		m.log.Warn("refusing to delete recording", "file", r.Filename, "err", err)
		return false
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		m.log.Warn("delete recording", "file", r.Filename, "err", err)
		return false
	}
	if err := m.store.DeleteRecording(r.ID); err != nil {
		m.log.Warn("de-index recording", "file", r.Filename, "err", err)
	}
	m.removeDerived(r.Filename)
	m.removeChatSidecars(r.Filename)
	m.log.Info("recording deleted by retention policy", "file", r.Filename, "reason", reason)
	return true
}

// ErrSegmentLive refuses a delete of a segment a recorder is still writing.
//
// It unwraps to db.ErrStateConflict so the HTTP surface answers 409 without
// having to learn about this package: writeStoreError already maps that
// sentinel, and passes the sentence below through to the operator unchanged.
//
// dest names the file destination whose output it is, when it is one: the
// advice differs, and the old single sentence told an operator to stop a
// recording that had nothing to do with the file.
var ErrSegmentLive error = liveSegmentError{}

type liveSegmentError struct{ dest string }

func (e liveSegmentError) Error() string {
	if e.dest != "" {
		return fmt.Sprintf("file destination %q may still be writing this file; stop that "+
			"destination, then delete it once the file has gone two minutes without changing "+
			"and is older than one recording segment length", e.dest)
	}
	return "the recorder is still writing this segment; turn recording off, or wait for it to " +
		"roll over into the next file, and then delete it"
}

// Is makes every liveSegmentError match ErrSegmentLive, whichever writer it names.
func (liveSegmentError) Is(target error) bool {
	_, ok := target.(liveSegmentError)
	return ok
}

func (liveSegmentError) Unwrap() error { return db.ErrStateConflict }

// Delete removes one recording by id, for the UI's delete button.
func (m *Manager) Delete(id int64) error {
	r, err := m.store.GetRecording(id)
	if err != nil {
		return err
	}

	// THE DELETE BUTTON COULD UNLINK THE FILE FFMPEG WAS WRITING INTO.
	//
	// Sweep has refused this since #504 and Delete never learned it, so the one
	// deletion path a human drives was the one with no guard: DELETE
	// /recordings/427 on a segment the recorder held open answered
	// {"status":"deleted"}, the file was unlinked, and the recorder went on
	// appending to a dead inode. The operator lost the tail of a live archive
	// they cannot re-shoot, the bytes stayed charged to the volume until the
	// process exited, and Usage() -- which reads the index, not the disk --
	// stopped counting them, so nothing on the page said a word.
	//
	// Refusing costs at most a segment: the recorder rolls over on its own and
	// the file becomes deletable, which is what the message tells the operator.
	//
	// The window is a proxy for "a recorder holds it open", and a proxy that
	// outlives the recorder: with recording switched off the engine has stopped
	// it, yet its last segment stayed undeletable for up to segmentSeconds + 2
	// min, refused with advice -- stop the recording -- the operator had already
	// taken (exploratory run, row 35). So with no recorder running the
	// recorder's own files are exempt. Only its own: a file destination writes
	// into this same directory whether recording is on or not, and its outputs
	// keep the guard. The engine clears its recorder slot before the child has
	// finished exiting, and a deleted source's engine leaves the manager's map
	// before it stops, so the probe counts both until Stop returns (see
	// engine.Engine.RecorderRunning and Manager.RecorderRunning): a recorder
	// still finalising its segment keeps that segment guarded.
	recs, err := m.store.ListRecordings()
	if err != nil {
		return err
	}
	segSeconds, recorderLive := m.segmentSeconds()
	// The setting is only a stand-in for the fact. When the owner of the
	// recorders can answer directly it does, both ways: the free-space floor
	// stops the recorder with recording.enabled still on, and a recorder is
	// still alive between the setting going off and the engine's reconcile
	// acting on it. See WithRecorderProbe.
	if m.recorderRunning != nil {
		recorderLive = m.recorderRunning()
	}
	// held and the recent-modification test are for the long file destination
	// output the window has lost sight of; see writing.go. They only widen what
	// counts as live: the recording-off exemption below still applies to a
	// recorder's own segment, unless a writer reports it.
	now := time.Now()
	held := m.reportedWriting()[r.Filename]
	if held || liveSegments(recs, liveWindow(segSeconds), now)[r.Filename] || m.modifiedRecently(r.Filename, now) {
		dest, err := m.destinationOutput(r.Filename)
		if err != nil {
			return err
		}
		if dest != "" {
			return fmt.Errorf("cannot delete %s: %w", r.Filename, liveSegmentError{dest: dest})
		}
		if held || recorderLive || !segname.IsRecorderSegment(r.Filename) {
			return fmt.Errorf("cannot delete %s: %w", r.Filename, ErrSegmentLive)
		}
	}

	path, err := m.Resolve(r.Filename)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := m.store.DeleteRecording(id); err != nil {
		return err
	}
	m.removeDerived(r.Filename)
	m.removeChatSidecars(r.Filename)
	// Its stems and transcript files, which no index carries and which the
	// sweeps cannot attribute to this recording on their own. See companions.go.
	survivors := make([]string, 0, len(recs))
	for _, other := range recs {
		if other.ID != r.ID {
			survivors = append(survivors, other.Filename)
		}
	}
	m.removeCompanions(r.Filename, survivors)
	// The session this belonged to may now be empty, and its span is wrong
	// either way. Both are cheap and both are wrong until something says so.
	if err := m.store.RecalcSessions(); err != nil {
		m.log.Warn("cannot recalculate session spans", "err", err)
	}
	if _, err := m.store.PruneEmptySessions(); err != nil {
		m.log.Warn("cannot prune empty sessions", "err", err)
	}
	if m.onChange != nil {
		m.onChange()
	}
	return nil
}

// Resolve turns an index filename into an absolute path, refusing anything
// that escapes the recordings directory. Every filesystem operation in this
// package goes through it, because the filename ultimately originates from a
// database row and must never be trusted as a path.
func (m *Manager) Resolve(name string) (string, error) {
	// BOTH separators, on every platform -- not just the local one.
	//
	// This read `strings.ContainsRune(name, os.PathSeparator)`, which is a
	// check whose MEANING CHANGES WITH GOOS: on Windows that constant is '\',
	// so a forward slash passed validation and filepath.Join happily turned
	// "a/b" into a path pointing into a subdirectory. Resolve("/etc/passwd")
	// returned <recordings>\etc\passwd instead of an error.
	//
	// The final prefix check below still contained it, so this was a breach of
	// the "a recording name is a bare filename" contract rather than a live
	// escape -- but it was the outer of two defences failing silently, and the
	// name it is validating comes from a database row. Note that the sibling
	// checks in internal/clips, internal/media and internal/api all had the
	// two-separator form already; this one copy drifted.
	if name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid recording name %q", name)
	}
	base, err := filepath.Abs(m.dir)
	if err != nil {
		return "", err
	}
	full := filepath.Join(base, name)
	if !strings.HasPrefix(full, base+string(os.PathSeparator)) {
		return "", fmt.Errorf("recording %q escapes the recordings directory", name)
	}
	return full, nil
}

// ResolveForWrite is Resolve for a file a process is about to CREATE: it
// returns a path that FFmpeg will accept, without ever putting existing footage
// at risk.
//
// FFmpeg refuses an existing output file and exits, so a destination writing to
// a fixed name dies permanently the first time it restarts — an ingest blip at
// 3am ends the recording for the night. The obvious repair, passing -y, is
// worse: every respawn would truncate the file, so a destination that flapped
// once would hand back an empty recording instead of a broken one.
//
// So the rule is: never destroy bytes. A name that is free, or that holds a
// zero-byte file left by a process that died before writing anything, is used
// as given — which keeps the ordinary case producing exactly the filename the
// operator configured. A name that holds real footage yields a timestamped
// sibling instead, so the restart lands beside the earlier take rather than on
// top of it.
//
// The timestamp is seconds-resolution and the counter covers the rest: two
// restarts inside one second is a crash loop, and a crash loop must not be able
// to make this function return a path that already has data in it.
func (m *Manager) ResolveForWrite(name string) (string, error) {
	full, err := m.Resolve(name)
	if err != nil {
		return "", err
	}
	if claim(full) {
		return full, nil
	}
	ext := filepath.Ext(full)
	stem := strings.TrimSuffix(full, ext)
	stamp := segname.FormatStamp(time.Now())
	for n := 0; n < 1000; n++ {
		cand := fmt.Sprintf("%s-%s%s", stem, stamp, ext)
		if n > 0 {
			cand = fmt.Sprintf("%s-%s-%d%s", stem, stamp, n, ext)
		}
		if claim(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("recording %q: no free filename", name)
}

// claim reports whether a path is now free for FFmpeg to create, clearing an
// empty leftover if that is all that stands in the way.
//
// The removal is what makes this different from a plain existence check.
// FFmpeg refuses ANY existing output path, so a zero-byte file left by a
// process that died before writing anything wedges the destination exactly as
// thoroughly as a full one — and unlike a full one, there is nothing in it to
// protect.
func claim(path string) bool {
	if !usable(path) {
		return false
	}
	err := os.Remove(path)
	return err == nil || errors.Is(err, os.ErrNotExist)
}

// usable reports whether a path can be written without losing anything: either
// nothing is there, or what is there is an empty file.
//
// A stat error other than "not found" counts as unusable. Guessing that an
// unreadable path is safe to overwrite is the one wrong answer here.
func usable(path string) bool {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Size() == 0
}

// DiskUsage reports total indexed bytes and the free space on the volume.
type DiskUsage struct {
	UsedBytes  int64  `json:"usedBytes"`
	FreeBytes  uint64 `json:"freeBytes"`
	TotalBytes uint64 `json:"totalBytes"`
	Count      int    `json:"count"`
	// Storage carries the free-space guard's verdict so the recordings page
	// can explain a recorder that stopped on its own.
	Storage StorageState `json:"storage"`
}

// Usage reports recordings disk usage.
func (m *Manager) Usage() (DiskUsage, error) {
	var u DiskUsage
	recs, err := m.store.ListRecordings()
	if err != nil {
		return u, err
	}
	u.Count = len(recs)
	u.Storage = m.Storage()
	for _, r := range recs {
		u.UsedBytes += r.Bytes
	}
	// Stems are not in the index — nothing indexes them — so without this a
	// stems-enabled install under-reports its own footprint by roughly the
	// track count. That is the direction that quietly fills a volume.
	if b, err := m.StemBytes(); err == nil {
		u.UsedBytes += b
	} else {
		m.log.Warn("stem usage unreadable; disk figure excludes stems", "err", err)
	}
	// Proxies and contact sheets are not in the index either, and a library
	// with a proxy per recording is not a small addition to the footprint.
	if b, err := media.Bytes(m.dir); err == nil {
		u.UsedBytes += b
	} else {
		m.log.Warn("derived-media usage unreadable; disk figure excludes proxies", "err", err)
	}
	free, total, err := m.measureFree()
	if err == nil {
		u.FreeBytes, u.TotalBytes = free, total
	}
	return u, nil
}

// SegmentPattern is the strftime output pattern one programme's recorder
// writes master segments to: rec-s<sourceID>-%Y%m%d-%H%M%S.mkv.
//
// THE PROGRAMME IS IN THE NAME because the directory is install-wide and every
// engine's recording manager scans all of it; the name is the only thing every
// scanner reads the same way. See Scan. It also keeps two programmes that start
// recording in the same second from opening the same file.
//
// The timestamp stays the last two hyphen-separated fields, which is what
// startTimeFromName, the stem pattern and ParseStemFilename already key on.
// The format itself is package segname's.
func SegmentPattern(dir string, sourceID int64) string {
	return filepath.Join(dir, segname.Pattern(sourceID))
}

// SourceFromName reads the programme out of a master segment's filename, and
// reports false for a name that does not carry one -- a segment written before
// names did, or anything the recorder did not write. It never guesses.
func SourceFromName(name string) (int64, bool) { return segname.Source(name) }

func isRecording(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".mkv" || ext == ".mp4" || ext == ".ts"
}

// startTimeFromName recovers the segment start from the strftime-formatted
// filename the recorder writes (rec-s3-20240115-143000.mkv), falling back to
// the file's mtime. The name is more accurate: mtime moves as the file is
// written.
func startTimeFromName(name string, fallback time.Time) time.Time {
	if t, ok := segname.TrailingStamp(name); ok {
		return t
	}
	return fallback
}
