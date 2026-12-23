import type { KeyFace, KeyTone } from "./keyFace.js";
import { t } from "./i18n.js";

// What a key shows. The manifest declares one state per entry here for every key
// action, in this order, each with its own image (the colour family). The state index is the only thing
// the device draws, so the order here and the order in manifest.json must
// match. test/manifest.test.ts enforces that.

export const KEY_STATE = {
  idle: 0,
  live: 1,
  warn: 2,
  error: 3,
  held: 4,
  unbound: 5,
  halted: 6,
  needsAdmin: 7,
  muted: 8,
  restarted: 9,
  unavailable: 10,
} as const satisfies Record<KeyTone, number>;

export function stateFor(tone: KeyTone): number {
  return KEY_STATE[tone];
}

/** Keys are 72 px. A title past this many characters is cut, with an ellipsis. */
export const TITLE_MAX = 28;

export function clip(text: string, max = TITLE_MAX): string {
  const chars = [...text.trim()];
  return chars.length <= max ? chars.join("") : `${chars.slice(0, max - 1).join("")}…`;
}

/** About how many ems a string takes in the deck's bold type. Rounded up: too small still reads. */
export function emsOf(s: string): number {
  let ems = 0;
  for (const c of s) {
    if (/[\u1100-\u115F\u2E80-\uA4CF\uAC00-\uD7A3\uF900-\uFAFF\uFF00-\uFF60]/.test(c)) ems += 1;
    else if (/[ijlItfr .,:;·'|!()-]/.test(c)) ems += 0.35;
    else if (/[MWmwМШЩЖЮшщжюмы]/.test(c)) ems += 0.88;
    else if (/\p{Lu}/u.test(c)) ems += 0.72;
    else ems += 0.59;
  }
  return ems;
}

/** The width of a key in ems of its title: "Record off" just fits, "Hold to stop" loses both ends. */
const KEY_EMS = 5.3;
/** The most lines the key's own drawing leaves room for (src/keyImage.ts sizesFor). */
const WRAP_LINES = 4;

/** A piece of a line, and what stands before it: a space, or nothing when it is the rest of a word. */
interface Piece {
  text: string;
  before: " " | "";
}

/** Scripts that may break between any two characters. */
const CJK = /[\u3040-\u30FF\u4E00-\u9FFF\uAC00-\uD7A3]/;
/** Words made of parts break between them, which the rule below does not know. */
const PARTS = new Map(Object.entries({ Unreachable: 7, Reconnecting: 9, unavailable: 7, programme: 3, Unvollständig: 6, eingerichtet: 3 }));
/** A syllable's start: a consonant (or a pair written as one sound) with a vowel after it. */
const SYLLABLE = /^(?:schr|sch|[bcdfgpt]r|[bcfgp]l|gn|ch|sh|th|ph|sz|cz|rz|[^\P{L}aeiouyàâãáäåąçéèêëęíìîïıóòôõöúùûüаеёиоуыэюяіїє'ьъй])[aeiouyàâãáäåąéèêëęíìîïıóòôõöúùûüаеёиоуыэюяіїє]/iu;

/** Where a word too wide for a key may be broken, nearest the middle; undefined when nowhere is right. */
function breakAt(word: string): number | undefined {
  if (word.includes("{")) return undefined;
  const own = PARTS.get(word);
  if (own) return own;
  const hyphen = word.indexOf("-") + 1;
  if (hyphen > 1 && hyphen < word.length) return hyphen;
  const middle = Math.ceil(word.length / 2);
  if (CJK.test(word)) return Math.min(middle, 5);
  let best: number | undefined;
  for (let i = 3; i <= word.length - 3; i++) {
    if (SYLLABLE.test(word.slice(i)) && (best === undefined || Math.abs(i - middle) < Math.abs(best - middle))) best = i;
  }
  return best;
}

function piecesOf(line: string): Piece[] {
  const split = (word: string, before: Piece["before"]): Piece[] => {
    const at = emsOf(word) > KEY_EMS ? breakAt(word) : undefined;
    // Only a break that leaves both halves shorter, so this always ends.
    if (at === undefined || !(at > 0 && at < word.length)) return [{ text: word, before }];
    return [{ text: word.slice(0, at), before }, ...split(word.slice(at), "")];
  };
  return line.split(" ").flatMap((word) => split(word, " "));
}

/** Pieces joined into lines no wider than `ems`, a wider piece on a line of its own. */
function fill(pieces: Piece[], ems: number): string[] {
  const out: string[] = [];
  pieces.forEach(({ text, before }, i) => {
    const last = out.at(-1);
    // A word's first piece must leave room for the hyphen it will end its line with.
    const cut = pieces[i + 1]?.before === "" && !text.endsWith("-") && !CJK.test(text);
    if (last !== undefined && emsOf(last + before + text + (cut ? "-" : "")) <= ems) {
      out[out.length - 1] = last + before + text;
      return;
    }
    if (last !== undefined && before === "" && !last.endsWith("-") && !CJK.test(last)) out[out.length - 1] = `${last}-`;
    out.push(text);
  });
  return out;
}

/** One line in at most `most` lines. When that is too few, they share the excess evenly. */
function wrapLine(line: string, most: number): string[] {
  if (most < 2 || emsOf(line) <= KEY_EMS) return [line];
  const pieces = piecesOf(line);
  let ems = KEY_EMS;
  let lines = fill(pieces, ems);
  while (lines.length > most) lines = fill(pieces, (ems += 0.25));
  return lines;
}

/** A key's title, its long lines wrapped from the top while there is room. The app itself never wraps. */
export function wrapTitle(title: string): string {
  const lines = title.split("\n");
  let room = WRAP_LINES - lines.length;
  return lines
    .flatMap((line) => {
      const pieces = wrapLine(line, room + 1);
      room -= pieces.length - 1;
      return pieces;
    })
    .join("\n");
}

/**
 * The text under a destination key: its state, the classified cause, then the server's words, clipped.
 * With more than one issue open, " +N" ends the reason line (or the label, when there is none), and the
 * line is clipped short enough that the badge itself is never what is cut.
 */
export function titleFor(face: KeyFace, locale: string): string {
  const badge = face.more && face.more > 0 ? ` +${face.more}` : "";
  const label = t(locale, face.label, face.labelVars);
  const lines = [face.reason || !badge ? label : `${clip(label, TITLE_MAX - badge.length)}${badge}`];
  if (face.reason) lines.push(`${clip(t(locale, face.reason, face.reasonVars), TITLE_MAX - badge.length)}${badge}`);
  if (face.detail && !face.detailIsLog) lines.push(clip(face.detail));
  if (face.warning) lines.push(clip(t(locale, face.warning)));
  if (face.delaySeconds) lines.push(clip(delayMarker(face.delaySeconds, face.delayEffectiveSeconds, locale)));
  return lines.join("\n");
}

/**
 * Every current issue of a destination key, one line each, most severe first, then its warning: what the
 * property inspector lists, because a key can show only one and cannot be hovered. Unclipped: the
 * inspector has the room the key does not.
 */
export function issueLines(face: KeyFace, locale: string): string[] {
  const lines = (face.issues ?? []).map((i) => {
    const what = t(locale, i.key, i.vars);
    const head = i.state ? `${t(locale, i.state, i.stateVars)}: ${what}` : what;
    const extra = [i.detail, i.note].filter((x): x is string => typeof x === "string" && x !== "");
    return extra.length > 0 ? `${head}: ${extra.join(" — ")}` : head;
  });
  if (face.warning) {
    const w = t(locale, face.warning);
    lines.push(face.warningDetail ? `${w}: ${face.warningDetail}` : w);
  }
  return lines;
}

/** "Delay 30s", or "Delay 18/30s" while a dump has the delay running shorter than configured. */
export function delayMarker(seconds: number, effective: number | undefined, locale: string): string {
  if (effective !== undefined && effective < seconds) {
    return t(locale, "streamdeck.delay.dumped", { effective, seconds });
  }
  return t(locale, "streamdeck.delay.marker", { seconds });
}

/**
 * A stop key's text: the hold instruction, then what a completed hold would end. A stop key set to cut
 * the delayed tail says "Hold to cut" instead, so the operator knows what the hold does.
 */
export function stopTitle(
  count: number | undefined,
  locale: string,
  holdKey: "streamdeck.stop.hold" | "streamdeck.stop.holdCut" = "streamdeck.stop.hold",
): string {
  const hold = t(locale, holdKey);
  if (count === undefined) return [hold, t(locale, "streamdeck.stop.countFailed")].join("\n");
  const detail = count > 0 ? t(locale, "streamdeck.stop.youtube", { count }) : t(locale, "streamdeck.stop.noYoutube");
  return [hold, detail].join("\n");
}

/**
 * What a destination key's inspector lists. A destination's own face lists its issues; a face that is not
 * about the destination at all (not paired, unreachable, a refused token) is the one line that explains
 * why there is no list, so an unreachable install never reads as "nothing reported".
 */
export function inspectorLines(face: KeyFace, locale: string): string[] {
  if (face.issues || face.warning) return issueLines(face, locale);
  if (face.label.startsWith("streamdeck.state.")) return [];
  return [titleFor(face, locale).replaceAll("\n", ": ")];
}
