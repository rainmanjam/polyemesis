import { capabilityFor, supportOf } from "@/lib/capabilities";
import { platformName } from "@/lib/platforms";
import { causeLabel } from "@/lib/failureRemedy";
import { useState } from "react";
import { Link } from "react-router";
import {
  AlertTriangle,
  ChevronDown,
  ChevronUp,
  CircleStop,
  Info,
  KeyRound,
  MoreVertical,
  Pencil,
  Play,
  Radio,
  RefreshCw,
  Scissors,
  Square,
  Undo2,
  Trash2,
} from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { StatusDot } from "@/components/signature/StatusDot";
import { StatusReason } from "@/components/signature/StatusReason";
import { DelayPanel } from "@/components/DelayPanel";
import { RolloverPanel } from "@/components/RolloverPanel";
import { FailureRemedy } from "@/components/signature/FailureRemedy";
import { ConfirmDestructive } from "@/components/ConfirmDestructive";
import { KeyTestDialog } from "@/components/KeyTestDialog";
import { YouTubeVerticalSubRow } from "@/components/YouTubeVerticalSubRow";
import { ExperimentalBadge } from "@/components/Experimental";
import { FacebookStreamHealthPanel } from "@/components/FacebookStreamHealth";
import { useFacebookStreamHealth } from "@/hooks/useFacebookStreamHealth";
import { TrackSummary } from "@/components/signature/TrackRows";
import { useHeldStop, useSettledAction } from "@/features/destinations/useHeldStop";
import { undoSecondsLeft } from "@/lib/destinationAction";
import { Stat } from "@/components/signature/Stat";
import { duration, kbps } from "@/lib/format";
import { toneBadge, toneForState } from "@/lib/signal";
import { reportingStreamCount } from "@/lib/stream-health";
import type { DelayDumpResult, DestStatus, FailureReason } from "@/lib/types";
import { useT, useTN, useStateLabel, type Translator } from "@/lib/i18n";
import { cn } from "@/lib/utils";
import { destinationInPlay, destinationOnAir, destinationShownState, processRunning } from "@/lib/liveness";
import { destinationStatus } from "@/lib/status";

/** Platforms that have shut down, with the sentence the card shows for them.
 *
 *  Keyed on `platform` and translated here rather than rendering the server's
 *  `retired` text, because that text is English for API clients. A row on one
 *  of these reads `enabled: false` on every fetch and the server refuses a
 *  start, so Start is greyed out with the reason rather than offered and
 *  answered with an error. The row is kept, not hidden: its settings are the
 *  operator's to read, and Delete is still in the menu. */
const RETIRED_PLATFORM = {
  trovo: "dash.platformRetired.trovo",
} as const;

function speedTone(running: boolean, speed: number): "muted" | "warn" | "default" {
  if (!running || speed === 0) return "muted";
  return speed < 0.95 ? "warn" : "default";
}

function failureReasonText(t: Translator, reason: FailureReason): string {
  if (reason.urlFix) return t("reason.urlFix.cause");
  if (reason.cause === "unknown" && reason.line) {
    return `${causeLabel(t, reason.cause)} — ${t("reason.ffmpegSaid", { line: reason.line })}`;
  }
  return causeLabel(t, reason.cause);
}

/** One destination, as shown on the dashboard.
 *
 *  The card answers three questions in reading order: is it up, what is it
 *  sending, and how is it performing. "What is it sending" is one block with
 *  two rows rather than two blocks, because video and audio are a pair — a
 *  platform that will not take the source video is exactly the platform whose
 *  audio mix you are also about to check. That pairing is deliberately above
 *  the stats; it is the thing this product exists to make obvious. */
export function DestinationCard({
  dest,
  onStart,
  onStop,
  onStopNow,
  onDump,
  onRestart,
  onEdit,
  onDelete,
  onRefreshKey,
  onEndBroadcast,
  onMoveEarlier,
  onMoveLater,
  canMoveEarlier,
  canMoveLater,
  busy,
  domId,
  trackLabels,
  trackCount,
  vertical,
  verticalBusy,
  onVerticalStart,
  onVerticalStop,
  onVerticalRestart,
}: Readonly<{
  dest: DestStatus;
  /** The YouTube vertical half of this destination, when it has one (#7). Drawn
   *  as a sub-row with its own controls. Absent for every other row. */
  vertical?: DestStatus;
  verticalBusy?: boolean;
  onVerticalStart?: () => void;
  onVerticalStop?: () => void;
  onVerticalRestart?: () => void;
  onStart: () => void;
  onStop: () => void;
  /** The broadcast delay's "Stop now" (#11): stop and discard the buffered
   *  tail, or cut a tail already draining. Optional: only a delayed
   *  destination is offered it. */
  onStopNow?: () => void;
  /** The broadcast delay's Dump: drop the newest part of the buffer and stay
   *  on the air. Resolves with the server's figures; the card's own confirm
   *  dialog stands in front of it. Optional: only a delayed destination is
   *  offered it. */
  onDump?: (seconds?: number) => Promise<DelayDumpResult>;
  onRestart: () => void;
  onEdit: () => void;
  onDelete: () => void;
  onRefreshKey: () => void;
  /** Ends the platform-side broadcast. Optional because only Facebook has one
   *  to end, and a card for a destination that cannot do this is given no
   *  handler rather than a handler it must remember not to call. */
  onEndBroadcast?: () => void | Promise<void>;
  onMoveEarlier: () => void;
  onMoveLater: () => void;
  canMoveEarlier: boolean;
  canMoveLater: boolean;
  busy?: boolean;
  /** An anchor for the dashboard's attention list to send the operator to.
   *
   *  Optional because a card that nothing links to should not be a tab stop:
   *  `tabIndex={-1}` below is what makes focus() land here, and adding it to
   *  every card unconditionally would put a stop with no controls on it between
   *  each pair of real ones. */
  domId?: string;
  /** What the operator calls each ingest track, indexed by track index, for
   *  the tooltips on the audio chips.
   *
   *  Passed in rather than read from a hook here, and that is not ceremony:
   *  useLiveData THROWS outside its provider, and this component is rendered
   *  directly in its own tests. A hook would have made naming a track cost a
   *  provider in every test that touches a destination card.
   *
   *  Optional, and null is a meaningful value: it means "no names are known
   *  for THIS destination's programme", which is the honest answer on a
   *  multi-programme install where the source snapshot describes a different
   *  one. See lib/trackLabels.ts. */
  trackLabels?: (string | undefined)[] | null;
  /** How many audio tracks this destination's programme's ingest carries, or
   *  null when not known here -- same scoping as trackLabels. Sizes the track
   *  chips, which used to be six whatever the ingest carried. */
  trackCount?: number | null;
}>) {
  const t = useT();
  const tn = useTN();
  // The two halves of #506: a stop that can be taken back, and a refusal to
  // honour a click on a button whose action changed a moment ago.
  const held = useHeldStop(onStop);
  const { unsettled } = useSettledAction(dest.enabled);
  const stateLabel = useStateLabel();
  // What the badge and its tone say: "running" reads as starting until this
  // run has carried media (see destinationShownState). `running` below stays
  // the server's word, because it gates the live readings, and a starting
  // process's 0 kbps and blank uptime are true.
  const shownState = destinationShownState(dest.process);
  const inPlay = destinationInPlay(dest);
  const tone = inPlay ? toneForState(shownState) : "idle";
  const running = processRunning(dest.process);
  const progress = dest.process?.progress;
  const warnings = dest.warnings ?? [];
  const reason = dest.enabled ? dest.reason : undefined;
  const platformLabel = platformName(dest.platform);
  // Offered where the platform hands the key over (the capability matrix says
  // "yes"): custom, Vimeo, X and Rumble have no key API, and the server answers
  // a refresh there with a 400.
  const canRefreshKey = supportOf(capabilityFor(dest.platform), "streamKey") === "yes";
  const retiredKey =
    dest.platform in RETIRED_PLATFORM
      ? RETIRED_PLATFORM[dest.platform as keyof typeof RETIRED_PLATFORM]
      : null;

  /* --- Facebook broadcast lifecycle -------------------------------------
   *
   *  GATED ON PLATFORM SELECTION, NOT DISABLED, which is the rule this file's
   *  kebab already follows one item up: "Refresh stream key" is HIDDEN where
   *  the platform has no key API rather than greyed out, because a control that cannot do
   *  anything is not made better by being visible and dead. Same here, plus
   *  the id: without a live video there is no broadcast to end and nothing to
   *  read health from, so the pair appears exactly when both are true. */
  const isFacebook = dest.platform === "facebook";
  const liveVideoId = dest.facebookBroadcastId;
  const hasFacebookBroadcast = isFacebook && !!liveVideoId;
  const canEndBroadcast = hasFacebookBroadcast && !!onEndBroadcast;

  const [endOpen, setEndOpen] = useState(false);
  // Twitch alone has a private test, and only a stopped destination takes one.
  const canTestKey = dest.platform === "twitch" && dest.kind === "rtmp" && !inPlay;
  const [keyTestOpen, setKeyTestOpen] = useState(false);

  // One poll per Facebook card with a broadcast, and the card owns it so the
  // pane and the confirmation read the same reading rather than asking twice.
  const health = useFacebookStreamHealth(dest.id, hasFacebookBroadcast);

  /* The consequences panel, and every row in it is a number that was actually
   * measured. THIS IS RULE ONE APPLIED TO A DIALOG: the pane below refuses to
   * render an unreported bitrate as 0, and a confirmation that says
   * "Minutes on air 0" over a stream that has been up for forty seconds is the
   * same false report with a bigger button under it.
   *
   * So each row is conditional on knowing its number, and a dialog with no
   * rows draws no panel at all — ConfirmDestructive already guards on length. */
  const uptimeSec = running ? (dest.process?.uptimeSec ?? 0) : 0;
  const streamCount =
    health.kind === "ok" ? reportingStreamCount(health.streams) : 0;
  const consequences: { label: string; count: number }[] = [];
  // Below a minute this row is ABSENT rather than zero. `Math.floor(40/60)` is
  // 0, and 0 in a panel headed "What this ends" says the broadcast has not
  // started — which is exactly wrong at the moment somebody is ending it.
  if (uptimeSec >= 60) {
    consequences.push({
      label: t("dash.minutesOnAir"),
      count: Math.floor(uptimeSec / 60),
    });
  }
  // Only when Facebook is describing at least one. A "0" here reads as "this
  // does nothing", and that is false: the broadcast node still goes to VOD
  // whether or not an ingest stream is currently attached to it.
  if (streamCount > 0) {
    consequences.push({ label: t("dash.ingestStreamsEnding"), count: streamCount });
  }

  // No rendition id is passthrough. The id is checked rather than the name so a
  // status snapshot that arrives without one cannot make a re-encoded
  // destination read as "source, copied", which is the one thing here that
  // would send someone looking for a fault in the wrong place.
  const video = dest.renditionId
    ? dest.renditionName || `rendition ${dest.renditionId}`
    // One name for the free state, everywhere. It read four different ways
    // across the UI — "passthrough · copy" here, "Passthrough — source, copied"
    // in the dialog, "Ingest (passthrough)" in playout — for one concept, which
    // is how Wowza ended up shipping "Encode", "Preset" and "Stream Name Group"
    // for a single thing.
    : "source, copied";

  const renderStartStop = () => {
    if (held.pending) {
      return (
        <Button
          variant="secondary"
          size="sm"
          className="flex-1"
          onClick={held.cancel}
          aria-label={t("i18nSweep.undoStopping", { name: dest.name })}
        >
          <Undo2 /> {t("i18nSweep.undoCountdown", { seconds: undoSecondsLeft(held.remaining) })}
        </Button>
      );
    }
    if (dest.enabled) {
      return (
        <Button
          variant="outline"
          size="sm"
          className="flex-1"
          onClick={held.hold}
          disabled={busy || unsettled}
          // Says WHY it is refusing. A control that greys out for under a
          // second with no explanation reads as a glitch, and the operator
          // clicks again rather than pausing -- which is the behaviour the
          // guard exists to interrupt.
          title={
            unsettled
              ? t("i18nSweep.justChangedToStop")
              : t("i18nSweep.stopNamed", { name: dest.name })
          }
        >
          <Square /> {t("common.stop")}
        </Button>
      );
    }
    let startTitle: string;
    if (retiredKey) startTitle = t(retiredKey);
    else if (unsettled) startTitle = t("i18nSweep.justChangedToStart");
    else startTitle = t("i18nSweep.startNamed", { name: dest.name });
    return (
      <Button
        variant="outline"
        size="sm"
        className="flex-1"
        onClick={onStart}
        disabled={busy || unsettled || !!retiredKey}
        title={startTitle}
      >
        <Play /> {t("common.start")}
      </Button>
    );
  };

  const renderHeadline = () => (
    <>
        {/* --- what does this platform get? the headline fact --- */}
        <div className="rounded-md border border-border bg-background">
          {/* Both rows link to the page that edits them, so the fact you are
              reading is the thing you click. */}
          <Link
            to="/renditions"
            className="group flex items-center justify-between gap-2 px-2 py-1.5 transition-colors hover:bg-muted"
          >
            <span className="font-mono text-[10px] uppercase tracking-wide text-muted-foreground">
              {t("route.video")}
            </span>
            <span className="truncate font-mono text-[10px] text-muted-foreground group-hover:text-foreground">
              {video}
            </span>
          </Link>
          <Link
            to={`/routing/${dest.id}`}
            className="group flex items-center justify-between gap-2 border-t border-border px-2 py-1.5 transition-colors hover:bg-muted"
          >
            <div className="flex min-w-0 items-center gap-2">
              <span className="font-mono text-[10px] uppercase tracking-wide text-muted-foreground">
                {t("route.audio")}
              </span>
              <TrackSummary tracks={dest.tracks} labels={trackLabels} count={trackCount} />
            </div>
            <span className="truncate font-mono text-[10px] text-muted-foreground group-hover:text-foreground">
              {dest.summary || t("automod.notConfigured")}
            </span>
          </Link>
        </div>

    </>
  );
  const renderPerformance = () => (
    <>
        {/* --- performance --- */}
        {/* Bitrate and uptime lead. They are the two figures an operator reads to
            know a destination is up and moving.

            THE COUNTERS ARE SECONDARY, not removed. Restarts, dropped, duplicated
            and speed are the evidence when something is wrong, and they keep the
            same gating and dash-not-zero rules they had (#787): cumulative over a
            run, so they are shown only while the encoder is measuring. What
            changed is the weight. A zero is muted and a non-zero warn, and the row
            sits quietly beneath the primary pair instead of matching it. */}
        <div className="grid grid-cols-2 gap-2">
          <Stat
            labelKey="dest.bitrate"
            value={running ? kbps(progress?.bitrateKbps ?? 0) : "—"}
            tone={running ? "default" : "muted"}
          />
          <Stat
            labelKey="dest.uptime"
            value={running ? duration(dest.process?.uptimeSec ?? 0) : "—"}
            tone={running ? "default" : "muted"}
          />
        </div>
    </>
  );
  const renderCounters = () => (
    <div
      data-testid="card-secondary-stats"
      className="grid grid-cols-4 gap-2 border-t border-border pt-2"
    >
      <Stat
        labelKey="dest.restarts"
        value={dest.process ? (dest.process.restarts ?? 0) : "—"}
        tone={dest.process && (dest.process.restarts ?? 0) > 0 ? "warn" : "muted"}
      />
      <Stat
        labelKey="dest.dropped"
        value={running && progress ? (progress.dropFrames ?? 0) : "—"}
        tone={running && (progress?.dropFrames ?? 0) > 0 ? "warn" : "muted"}
      />
      <Stat
        labelKey="dest.duplicated"
        value={running && progress ? (progress.dupFrames ?? 0) : "—"}
        tone={running && (progress?.dupFrames ?? 0) > 0 ? "warn" : "muted"}
      />
      <Stat
        labelKey="dest.speed"
        value={running && (progress?.speed ?? 0) > 0 ? `${(progress?.speed ?? 0).toFixed(2)}x` : "—"}
        tone={speedTone(running, progress?.speed ?? 0)}
      />
    </div>
  );

  const renderProblems = () => (
    <>
        {/* --- problems --- */}
        {/* B1: every problem row names its reason, the failing step and the
            as-of time. dest.error is shared by a routing compile failure, a
            live child error and a missing programme engine, and the card cannot
            tell which, so the step is left unreported rather than guessed. The
            server does not yet send when a reading was taken, so the as-of line
            says so. */}
        {dest.error && (
          <div className="flex items-start gap-1.5 rounded border border-down/30 bg-down-dim px-2 py-1 text-sm text-down">
            <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
            <StatusReason reason={dest.error} step={null} asOf={null} />
          </div>
        )}
        {/* #20: WHY, classified. Shown in place of the raw lastError when the
            server classified the failure, because "Stream key rejected" is the
            sentence an operator acts on and the exit status in front of
            FFmpeg's last line is not. The raw line survives for an unknown
            cause, which is the one case it is the only clue. Rendered while
            RUNNING too: a slow upload does not exit, and it is the cause most
            in need of naming. */}
        {!dest.error && reason && (
          <div
            data-testid="card-failure-reason"
            className={cn(
              "flex flex-col gap-1.5 rounded border px-2 py-1 text-sm",
              reason.held ? "border-down/30 bg-down-dim text-down" : "border-warn/30 bg-warn-dim text-warn",
            )}
          >
            <div className="flex items-start gap-1.5">
              <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
              <StatusReason
                reason={
                  // The URL the server can prove wrong outranks whatever FFmpeg's
                  // output looked like: an IVS ingest refusing a missing /app
                  // reads as a refused key, and used to read as TLS.
                  failureReasonText(t, reason)
                }
                step={t("foundation.status.step.destination", { platform: platformLabel })}
                asOf={reason.at}
              />
            </div>
            {reason.held && (
              <p className="text-[11px]">{t("reason.held", { count: reason.rejections ?? 0 })}</p>
            )}
            {/* A9: what to do about it, and the control that does it. A
                rotated key already has its own one-click fix below, so the
                generic advice would only compete with it. */}
            {reason.urlFix && (
              <div className="flex flex-col items-start gap-1" data-testid="card-url-fix">
                <p className="text-[11px] leading-snug">
                  {t("reason.urlFix.remedy", { url: reason.urlFix })}
                </p>
                <Button size="sm" variant="outline" onClick={onEdit}>
                  <Pencil /> {t("reason.action.edit")}
                </Button>
              </div>
            )}
            {!reason.keyChanged && !reason.urlFix && (
              <FailureRemedy
                cause={reason.cause}
                process={dest.process?.name ?? `dest:${dest.id}`}
                onEdit={onEdit}
              />
            )}
            {(reason.held || reason.keyChanged) && (
              <div className="flex flex-wrap gap-1.5">
                {reason.keyChanged && (
                  <Button size="sm" variant="secondary" onClick={onRefreshKey}>
                    <KeyRound /> {t("reason.keyChanged", { platform: platformLabel })}
                  </Button>
                )}
                {reason.held && (
                  <Button size="sm" variant="outline" onClick={onRestart} disabled={busy}>
                    <RefreshCw /> {t("reason.retry")}
                  </Button>
                )}
              </div>
            )}
          </div>
        )}
        {!dest.error && !reason && dest.process?.lastError && !running && (
          <div className="flex items-start gap-1.5 rounded border border-warn/30 bg-warn-dim px-2 py-1 text-sm text-warn">
            <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
            <StatusReason
              reason={dest.process.lastError}
              step={t("foundation.status.step.destination", {
                platform: platformName(dest.platform),
              })}
              asOf={null}
            />
          </div>
        )}
        {/* THE STOP THAT WAS NOT CONFIRMED.
            A WARNING, not a control: by the time this arrives the SIGKILL has
            been issued and not waited for, so there is nothing left to prevent
            — only something to say. And it is the one thing `process.state`
            cannot say, because it reads "stopped" on both of Stop's arms
            (engine/status.go:41-50). Without this, a stop that left a child
            possibly still publishing to the platform drew byte-for-byte
            identically to a clean one, and the operator's next move — starting
            it again — is the move that produces two encoders on one stream key.
            Amber rather than red for the same reason the field is not `error`:
            the row is fine and the stop was issued. It is the observation that
            is missing, not the destination. */}
        <DelayPanel dest={dest} onCutNow={onStopNow} onDump={onDump} busy={busy} />
        <RolloverPanel dest={dest} />
        {dest.stopWarning && (
          <div className="flex items-start gap-1.5 rounded border border-warn/30 bg-warn-dim px-2 py-1 text-sm text-warn">
            <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
            <StatusReason reason={dest.stopWarning} step={t("foundation.status.step.stop")} asOf={null} />
          </div>
        )}
    </>
  );
  const renderNotes = () => (
    <>
        {/* What Enhanced Broadcasting decided for THIS run.
            MUTED, NOT AMBER, and never behind an alert triangle. Twitch grants
            it only to a client with a supported GPU and a rented server has
            none, so on most installs the fallback happens every time, for ever
            — an operator who is shown a warning every broadcast learns to
            ignore warnings. The toggle in the dialog promises this sentence;
            this is where it is kept. */}
        {/* The badge, and NOT the full <Experimental> block. This is the one
            place the operator is sent for the go-live decision — the dialog
            toggle and the routing editor both point here — so it has to carry
            the label, or the caveat stops exactly where the answer starts. But
            it renders on every broadcast, so a paragraph here would be the
            "warning every time" this note's own comment exists to avoid. The
            claim itself is stated in full where the feature is switched on. */}
        {dest.multitrackNote && (
          <div className="flex items-start gap-1.5 text-sm text-muted-foreground">
            <Info className="mt-0.5 h-3 w-3 shrink-0" />
            <span className="break-words">
              <ExperimentalBadge className="mr-1 align-[1px]" />
              {dest.multitrackNote}
            </span>
          </div>
        )}
        {/* Advisory only. Twitch agreed and said something about it; the
            destination IS publishing. Rendering these as faults would make an
            optional annotation look like the reason a stream is not working. */}
        {(dest.multitrackDivergences ?? []).map((d) => (
          <div
            key={`${d.field}:${d.detail}`}
            className="flex items-start gap-1.5 pl-4 text-sm text-muted-foreground"
          >
            <span className="break-words">{d.detail}</span>
          </div>
        ))}
        {/* One track short of what was configured, and the destination is
            otherwise fine — so this is stated rather than alarmed about. It
            exists because the alternative was silence: two audio tracks pushed
            at a one-track ingest with nothing anywhere saying so. */}
        {dest.vodAudioDropped && (
          <div className="flex items-start gap-1.5 text-sm text-muted-foreground">
            <Info className="mt-0.5 h-3 w-3 shrink-0" />
            <span className="break-words">{dest.vodAudioDropped}</span>
          </div>
        )}

        {/* A backup nobody can see is worse than none: the operator believes
            they have redundancy. So its state is rendered beside the primary's
            whether it is healthy or not. */}
        {dest.backupProcess && (
          <div className="flex items-center gap-1.5 text-sm text-muted-foreground">
            <span>{t("i18nSweep.backupFeed")}</span>
            {/* Through toneForState, like every other state in the app. The
                two hand-written classes this replaced were `text-ok` and
                `text-warn`: there was no --color-ok token then (--ok, the
                old --live renamed, arrived in 2026-11), so Tailwind never
                emitted the first one and a *healthy* backup rendered in plain
                body text while an unhealthy one was amber — the two states
                were told apart only by the presence of colour, and the good
                one was the invisible half. The raw `state` string was also
                escaping the catalogue untranslated. */}
            <StatusDot tone={toneForState(dest.backupProcess.state)} size="sm" />
            <span>{stateLabel(dest.backupProcess.state)}</span>
          </div>
        )}
        {dest.backupError && (
          <div className="flex items-start gap-1.5 text-sm text-warn">
            <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
            <span>{dest.backupError}</span>
          </div>
        )}

        {/* A public event page was created on the operator's behalf; giving
            them no way to reach it is half a feature. It also makes a dead
            broadcast legible — when this link 404s, they can see for
            themselves what happened. */}
        {dest.facebookBroadcastId && (
          <a
            href={`https://facebook.com/${dest.facebookBroadcastId}`}
            target="_blank"
            rel="noreferrer"
            className="text-sm text-muted-foreground underline underline-offset-2 hover:text-foreground"
          >
            {t("i18nSweep.scheduledFacebook")}
          </a>
        )}

        {/* WHERE THE FOOTAGE ACTUALLY WENT.
            A file destination never overwrites an earlier take, so a respawn
            whose configured name already holds bytes is given a timestamped
            sibling. That is correct and is not an error -- which is why this is
            muted text beside the artefact link above rather than a warning tone.
            What it fixes is silence: before it, the name the operator configured
            held a container header and no video, and the only trace of the real
            file was a restart counter moving from 0 to 1.

            One key for the whole sentence; the file name is a slot, so each
            language puts it where its own word order wants it. */}
        {dest.rolledOverTo && (
          <p className="text-sm text-muted-foreground">
            {tn("dash.rolledOverTo", {
              file: <span className="font-mono">{dest.rolledOverTo.split("/").pop()}</span>,
            })}
          </p>
        )}


        {/* Facebook's own view of the ingest, under the link to the artefact it
            describes. Rendered only for Facebook, for the reason set out at the
            top of that file: Twitch publishes no bitrate or frame rate at all,
            so a pane on its card would be a control that cannot do anything and
            an implication that Twitch is failing to answer. */}
        {hasFacebookBroadcast && <FacebookStreamHealthPanel state={health} />}
    </>
  );

  return (
    <Card
      id={domId}
      // -1, not 0: reachable by the summary above and by nothing else.
      // `focus:` rather than `focus-visible:` on purpose — this focus arrives
      // from a mouse click on another element, which is exactly the case
      // focus-visible suppresses, and a jump that lands with no ring is a jump
      // that does not say where it landed.
      // The one exception to index.css's single :focus-visible rule, for that
      // reason: [data-jump-target] draws the same 2px --ring outline on :focus.
      tabIndex={domId ? -1 : undefined}
      data-jump-target=""
      className="overflow-hidden"
    >
      <CardContent className="flex flex-col gap-2.5 p-3">
        {/* --- identity + state --- */}
        <div className="flex items-start justify-between gap-2">
          <div className="flex min-w-0 items-center gap-2">
            {/* The badge beside this names the state in words and carries the same
                tone, so the dot repeated it. Kept only for a stopped card, where the
                badge is an outline and the dot is the one mark of its tone. */}
            {!dest.enabled && (
              <span data-testid="card-status-dot">
                <StatusDot tone={tone} />
              </span>
            )}
            <div className="min-w-0">
              <div className="truncate text-[13px] font-semibold leading-tight">{dest.name}</div>
              <div className="font-mono text-[10px] leading-tight text-muted-foreground">
                {platformName(dest.platform)} · {dest.kind.toUpperCase()}
              </div>
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-1">
            {/* app-council A2: a switched-off card says Off, not Stopped, so it
                is not read as a broadcast that ended. app-council A89: a
                running card's badge carries a glyph, so live does not rest on
                the fill colour alone. */}
            {/* On air is the tally lamp (2026-11 review): solid --tally under its
                own label, not the green that also means running and healthy. */}
            <Badge
              data-testid="card-state-badge"
              variant={inPlay ? toneBadge[tone] : "outline"}
              className={cn(
                destinationStatus(inPlay, shownState, dest.delay?.phase).lamp &&
                  "border-transparent bg-tally text-tally-foreground",
              )}
            >
              {destinationOnAir(dest) && (
                <Radio aria-hidden="true" data-badge-cue="on-air" className="h-3 w-3" />
              )}
              {t(destinationStatus(inPlay, shownState, dest.delay?.phase).labelKey)}
            </Badge>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="ghost" size="icon-sm" aria-label={t("i18nSweep.actionsFor", { name: dest.name })}>
                  <MoreVertical />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onSelect={onEdit}>
                  <Pencil /> {t("common.edit")}
                </DropdownMenuItem>
                <DropdownMenuItem asChild>
                  <Link to={`/routing/${dest.id}`}>
                    <KeyRound /> {t("i18nSweep.editRouting")}
                  </Link>
                </DropdownMenuItem>
                {dest.enabled && (
                  <DropdownMenuItem onSelect={onRestart}>
                    <RefreshCw /> {t("common.restart")}
                  </DropdownMenuItem>
                )}
                {canRefreshKey && !retiredKey && (
                  <DropdownMenuItem onSelect={onRefreshKey}>
                    <RefreshCw /> {t("i18nSweep.refreshStreamKey")}
                  </DropdownMenuItem>
                )}
                {canTestKey && (
                  <DropdownMenuItem onSelect={() => setKeyTestOpen(true)}>
                    <KeyRound /> {t("keyTest.menu")}
                  </DropdownMenuItem>
                )}
                {/* Below the separator, with Delete, because this reaches the
                    platform and the rest of this menu does not. Everything
                    above changes what polyemesis sends; this ends a public
                    broadcast that other people are watching. */}
                {canEndBroadcast && (
                  <>
                    <DropdownMenuSeparator />
                    <DropdownMenuItem destructive onSelect={() => setEndOpen(true)}>
                      <CircleStop /> {t("dash.endBroadcast")}
                    </DropdownMenuItem>
                  </>
                )}
                <DropdownMenuSeparator />
                <DropdownMenuItem destructive onSelect={onDelete}>
                  <Trash2 /> {t("common.delete")}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        </div>

        {renderHeadline()}
        {renderPerformance()}
        {renderCounters()}

        {renderProblems()}
        {retiredKey && (
          <output
            className="flex items-start gap-1.5 rounded border border-warn/30 bg-warn-dim px-2 py-1 text-sm text-warn"
            data-testid="dest-retired"
          >
            <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
            <div>
              <div className="font-medium">{t(retiredKey)}</div>
              <div className="text-xs">{t("dash.platformRetiredCannotStart")}</div>
            </div>
          </output>
        )}
        {warnings.map((w) => (
          <div key={w} className="flex items-start gap-1.5 text-sm text-warn">
            <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
            <span>{w}</span>
          </div>
        ))}

        {renderNotes()}

        {/* --- the one action that matters, plus display order --- */}
        <div className="flex gap-1.5">
          {/* THE HELD STOP, and the guard against the button inverting under a
              cursor. See lib/destinationAction.ts and #506.

              Undo rather than a dialog: stopping one destination is something
              an operator does often and deliberately, and a confirmation in
              front of a frequent deliberate action is trained away within a
              day -- after which it costs a click and protects nothing.

              The asymmetry that made this worth fixing at all: bulk stop-all
              already requires a server-side {"confirm": true}, and delete goes
              through ConfirmDestructive with a typed subject. The dangerous
              SPECIFIC action was the least protected one on the page. */}
          {renderStartStop()}
          {/* STOP NOW, for a delayed destination that is still on (#11). The
              plain Stop above plays the buffered tail out; this one discards
              it, so nothing more of this programme airs. No undo countdown:
              it can only ever put less on the air. */}
          {dest.enabled && !held.pending && (dest.delaySeconds ?? 0) > 0 && onStopNow && (
            <Button
              variant="outline"
              size="sm"
              onClick={onStopNow}
              disabled={busy}
              title={t("delay.stopNowTitle", { name: dest.name })}
              data-testid="delay-stop-now"
            >
              <Scissors /> {t("delay.stopNow")}
            </Button>
          )}
          {/* Buttons rather than drag: they work from the keyboard, and moving
              a card is only ever a rearrangement of the dashboard — nothing
              here restarts a stream. */}
          <Button
            variant="ghost"
            size="icon-sm"
            onClick={onMoveEarlier}
            disabled={!canMoveEarlier}
            aria-label={t("i18nSweep.moveEarlier", { name: dest.name })}
          >
            <ChevronUp />
          </Button>
          <Button
            variant="ghost"
            size="icon-sm"
            onClick={onMoveLater}
            disabled={!canMoveLater}
            aria-label={t("i18nSweep.moveLater", { name: dest.name })}
          >
            <ChevronDown />
          </Button>
        </div>

        {/* =================================================================
            ENDING A BROADCAST: WHY THIS DOES NOT SET requireTyping.

            requireTyping is reserved for things that do not come back, and
            nothing in this tree has ever set it for a non-deletion. Ending a
            live broadcast has an obvious claim on being the first — it is
            public, it is irreversible in the sense that the moment does not
            return, and it disconnects everyone currently watching. The claim
            was taken seriously and rejected, for two reasons that both point
            the same way.

            ONE. ON FACEBOOK, ENDING IS A TRANSITION AND NOT A DELETION. Meta's
            Broadcasting guide, verbatim: "This ends your broadcast and saves
            it as a video on demand (VOD)." Nothing is destroyed. The link four
            blocks above this one keeps resolving, to the same id, now playing
            the recording. Every other requireTyping call site in this tree
            takes something away that no longer exists afterwards — a
            recording, an upload, a source, a clip, a settings reset. This one
            leaves the artefact on the platform and changes its state. Typing
            a destination's name to confirm a state change would say those two
            things are the same weight, and the next time an operator meets a
            real one they will type through it.

            TWO, AND DECISIVE. THE SAME OUTCOME IS ALREADY ONE UNCONFIRMED
            CLICK AWAY, ON THIS CARD. Facebook documents two ways to end a
            broadcast, and the other one is the absence of bytes: "To end a
            broadcast, stop streaming live video data from your encoder to the
            stream URL or send a request to POST
            /<LIVE_VIDEO_ID>?end_live_video=true." The Stop button directly
            above ends this destination's encoder, and after Facebook's own
            four-second timeout the show is over exactly as much as it is via
            this menu item. Putting a typed challenge on the API path while the
            identical consequence sits behind a plain button in the same
            component does not add a control — it adds a ritual, and a ritual
            that guards nothing is precisely how ConfirmDestructive's own note
            says a control decays into a reflex.

            SO THE FRICTION IS THE DIALOG AND THE NUMBERS, WHICH IS THE PART
            THAT ACTUALLY HELPS. What goes wrong here is not "I did not mean to
            end a broadcast", it is "I ended the WRONG destination's broadcast"
            — and the fix for that is showing which one, with how long it has
            been on air and how many ingest streams stop, on the card the
            operator clicked. Confirming a number is a decision. Every number
            in that panel is measured or absent; none is a zero standing in for
            something we did not ask.

            IF THIS EVER STOPS BEING TRUE, REVISIT IT. The argument leans on
            two facts, both of them Facebook's: that the end produces a VOD
            rather than a deletion, and that stopping the encoder ends the show
            anyway. A platform where ending destroys the artefact, or where
            only the API can do it, is a different decision and should get one.
            ================================================================= */}
        {vertical && (
          <YouTubeVerticalSubRow
            horizontal={dest}
            vertical={vertical}
            busy={verticalBusy}
            onStart={() => onVerticalStart?.()}
            onStop={() => onVerticalStop?.()}
            onRestart={() => onVerticalRestart?.()}
          />
        )}
        {dest.youtubeVertical != null && !dest.youtubeVertical.pairingConfirmed && (
          <p className="mt-2 text-xs text-warn" data-testid="youtube-vertical-reminder">
            {t("wave3.vertical.reminder")}
          </p>
        )}
        {/* Mounted per opening, so a result never outlives its dialog. */}
        {keyTestOpen && (
          <KeyTestDialog id={dest.id} name={dest.name} onClose={() => setKeyTestOpen(false)} />
        )}
        {canEndBroadcast && (
          <ConfirmDestructive
            open={endOpen}
            onOpenChange={setEndOpen}
            subject={dest.name}
            title={t("dash.endBroadcastTitle", { name: dest.name })}
            description={t("dash.endBroadcastDescription")}
            consequences={consequences}
            // Not "This also removes": ending removes nothing. See the prop's
            // own comment in ConfirmDestructive.tsx.
            consequencesLabel={t("dash.endBroadcastEnds")}
            confirmLabel={t("dash.endBroadcast")}
            onConfirm={async () => {
              await onEndBroadcast?.();
            }}
          />
        )}
      </CardContent>
    </Card>
  );
}
