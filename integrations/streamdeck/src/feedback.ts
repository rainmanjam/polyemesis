// Which actions take a layout and its values. A dial's touch strip and the Stream Deck Neo's Infobar
// both draw layouts; a key draws neither. Kept out of plugin.ts so the branch can be tested.

import { readFileSync } from "node:fs";

interface FeedbackAction {
  isDial(): boolean;
  isNeoInfobar(): boolean;
}

// Every dial uses Elgato's $B1 layout, whose value is 108 px wide in 24 px semibold: room for a level, not
// for "Not paired". A longer word is drawn smaller instead of being cut.
const VALUE_WIDTH = 108;
const VALUE_SIZE = 24;
const VALUE_SMALLEST = 8;
/** The app's own font may run a little wider than the estimate. */
const MARGIN = 0.95;

/** About how many ems a string takes in the strip's bold type. Rounded up: too small still reads. */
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

export function valueSize(s: string): number {
  return Math.max(VALUE_SMALLEST, Math.min(VALUE_SIZE, Math.floor((VALUE_WIDTH * MARGIN) / emsOf(s))));
}

export async function sendFeedback(a: FeedbackAction, payload: Record<string, unknown>): Promise<void> {
  const send = (p: Record<string, unknown>) => (a as unknown as { setFeedback(p: Record<string, unknown>): Promise<void> }).setFeedback(p);
  if (a.isNeoInfobar()) return send(payload);
  if (!a.isDial()) return;
  const { value } = payload;
  // The size goes with every value, so a level after a long word is full size again.
  await send(typeof value === "string" ? { ...payload, value: { value, font: { size: valueSize(value), weight: 600 } } } : payload);
}

/** Only the Infobar's layout is set from code: a dial's is named in the manifest. */
export async function sendLayout(a: FeedbackAction, path: string): Promise<void> {
  if (a.isNeoInfobar()) {
    await (a as unknown as { setFeedbackLayout(p: string): Promise<void> }).setFeedbackLayout(path);
  }
}

/**
 * The picture in a dial's circle in the Stream Deck app. The app takes it from the action's first state,
 * not from the manifest's Encoder.Icon (seen in 8.0.0). For an action that is also a key, that is the key's
 * tile with its glyph in a corner, so the plain glyph is sent instead.
 */
export async function sendDialIcon(a: { isDial(): boolean }, icon: string, folder = new URL("../", import.meta.url)): Promise<void> {
  if (!a.isDial()) return;
  const png = readFileSync(new URL(`${icon}@2x.png`, folder)).toString("base64");
  await (a as unknown as { setImage(i: string): Promise<void> }).setImage(`data:image/png;base64,${png}`);
}
