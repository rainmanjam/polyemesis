import { t } from "./i18n.js";
import { ISSUE_RANK, faceOfDestination, type KeyFace } from "./keyFace.js";
import type { StreamDeckKey } from "./keys.js";
import type { DestStatus, StatusPayload, ViewersLive } from "./model.js";
import { viewersFeedback } from "./viewers.js";

// The Stream Deck Neo's Infobar, 232 x 50, display only. Line 1: how many destinations are live of
// those switched on. Line 2: the most serious problem, or with none the viewer total.
//
// THE FACE NEVER LIES, here as on a key: every destination is judged by the destination key's own face,
// so "live" means media has moved. Line 2 is built from catalogue keys only, never from server words,
// so no line of FFmpeg's log can reach it.

/** The layout the Infobar is set to on every appear; its item keys are StatusFeedback's. */
export const STATUS_LAYOUT = "layouts/status.json";

export interface StatusLine {
  [prop: string]: unknown;
  value: string;
  color: string;
  font: { size: number; weight: number };
}

export type StatusFeedback = { summary: StatusLine; detail: StatusLine };

// Text colours on the black bar: the key tiles' hues are darkened for white titles and would be dim.
const WHITE = "#FFFFFF";
const GREEN = "#4ADE80";
const AMBER = "#FBBF24";
const RED = "#F87171";
const BLUE = "#93C5FD";

/** How many narrow characters fit the bar at a type size. A CJK character or an emoji takes two. */
const WIDE = /[\u1100-\u115F\u2E80-\uA4CF\uAC00-\uD7A3\uF900-\uFAFF\uFF00-\uFF60]|\p{Extended_Pictographic}|\p{Regional_Indicator}/u;
const width = (s: string) => Array.from(s).reduce((n, c) => n + (WIDE.test(c) ? 2 : 1), 0);
// Budgeted for wide letters (Cyrillic, capitals): an underestimate would let the layout cut the cause.
const DETAIL = { size: 14, fits: 27 };
const DETAIL_SMALL = { size: 11, fits: 35 };
/** The least of a name worth showing beside its problem, ellipsis included. */
const NAME_MIN = 6;

/** Cuts text to a width, with an ellipsis. */
function shorten(s: string, max: number): string {
  if (width(s) <= max) return s;
  let out = "";
  for (const c of s) {
    if (width(out + c) > max - 1) break;
    out += c;
  }
  return `${out.trimEnd()}…`;
}

function line(value: string, color: string, size: number, weight = 400): StatusLine {
  return { value, color, font: { size, weight } };
}

function summaryLine(value: string, color: string): StatusLine {
  return line(value, color, width(value) > 22 ? 13 : 18, 700);
}

/** "name: cause". The name gives way, then the type size; the cause is never the part cut. */
function problemLine(name: string, cause: string, color: string): StatusLine {
  const rest = width(cause) + 2;
  const type = rest + Math.min(width(name), NAME_MIN) <= DETAIL.fits ? DETAIL : DETAIL_SMALL;
  return line(`${shorten(name, Math.max(NAME_MIN, type.fits - rest))}: ${cause}`, color, type.size);
}

/** Lines for a bar that cannot speak for the install: not paired, unreachable, refused. */
export function statusNotice(label: StreamDeckKey, locale: string): StatusFeedback {
  const color = label === "streamdeck.auth.notPaired" ? WHITE : RED;
  return { summary: summaryLine(t(locale, label), color), detail: line("", WHITE, DETAIL.size) };
}

interface Problem {
  /** Lower is worse. */
  rank: number;
  name: string;
  cause: string;
  color: string;
}

const TONE_COLOURS: Partial<Record<KeyFace["tone"], string>> = { error: RED, warn: AMBER, held: BLUE };
// Below every issue a destination key ranks: a dead backup, then starting, then switched on and off.
const AFTER_ISSUES = ISSUE_RANK.length;

function problemOf(dest: DestStatus, face: KeyFace, locale: string): Problem | undefined {
  const found = (rank: number, key: StreamDeckKey, vars: Record<string, string | number> | undefined, color: string) => ({
    rank,
    name: dest.name,
    cause: t(locale, key, vars),
    color,
  });
  const issue = face.issues?.[0];
  if (issue) {
    // "Kick: Unknown" says nothing: until the cause is known, the line says what the destination is doing.
    const unknown = issue.key === "streamdeck.reason.unknown" && issue.state !== undefined;
    const [key, vars] = unknown ? [issue.state!, issue.stateVars] : [issue.key, issue.vars];
    return found(ISSUE_RANK.indexOf(issue.kind), key, vars, TONE_COLOURS[issue.tone] ?? WHITE);
  }
  if (face.warning) return found(AFTER_ISSUES, face.warning, undefined, AMBER);
  switch (face.label) {
    case "streamdeck.state.starting":
    case "streamdeck.state.buffering":
    case "streamdeck.state.draining":
      return found(AFTER_ISSUES + 1, face.label, undefined, AMBER);
    case "streamdeck.state.off":
      return found(AFTER_ISSUES + 2, face.label, undefined, AMBER);
    default:
      return undefined;
  }
}

/** Switched on, or switched off and still sending: until its process has gone, or while its delayed tail airs. */
const onAir = (d: DestStatus) => d.enabled || (d.transitioning === true && d.process?.state === "running") || d.delay?.phase === "draining";

/**
 * Both lines, from one programme's status and the sampler's last answer (absent when the token may not
 * read it, or the read failed: line 2 is then empty rather than a guess).
 */
export function statusFeedback(
  payload: StatusPayload,
  sourceId: number | undefined,
  viewers: ViewersLive | undefined,
  locale: string,
): StatusFeedback {
  // The destination list is install-wide, so the programme is picked here.
  const all = (payload.destinations ?? []).filter((d) => sourceId === undefined || d.sourceId === sourceId);
  // A YouTube vertical half rides on its horizontal destination, as on the key: counted once.
  const on = all.filter(
    (d) => onAir(d) && !all.some((h) => h.youtubeVertical?.verticalId === d.id && onAir(h)),
  );
  const faces = on.map((dest) => ({ dest, face: faceOfDestination(payload, dest, sourceId) }));
  const live = faces.filter((f) => f.face.label === "streamdeck.state.live").length;

  let summary: StatusLine;
  if (on.length === 0) summary = summaryLine(t(locale, "streamdeck.state.off"), WHITE);
  else summary = summaryLine(t(locale, "streamdeck.status.liveOf", { live, on: on.length }), live === on.length ? GREEN : AMBER);

  const worst = faces
    .map((f) => problemOf(f.dest, f.face, locale))
    .filter((p): p is Problem => p !== undefined)
    .sort((a, b) => a.rank - b.rank)[0];
  if (worst) return { summary, detail: problemLine(worst.name, worst.cause, worst.color) };

  let total = "";
  if (viewers) {
    const v = viewersFeedback(viewers, undefined, locale);
    total = `${v.title}: ${v.value}`;
  }
  return { summary, detail: line(total, WHITE, DETAIL.size) };
}
