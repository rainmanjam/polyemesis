/* Telling an operator who is on another page, or another tab, that a
 * destination has just failed. What counts as failed is lib/attention's answer;
 * this adds only "newly", and the two opt-in signals. */

import { attention, type AttentionItem } from "./attention";
import type { DestinationId, Status } from "./types";

/** The destinations failed in this status, and those among them that were seen
 *  in another state before. `seen` carries that memory between calls.
 *
 *  The first sighting of a destination is never news, which covers first load:
 *  status is folded one programme per frame, so "the first frame" holds only
 *  some of the destinations. A missing status changes nothing, so a dropped
 *  socket does not announce the same failure again. */
export function newFailures(
  seen: Map<DestinationId, boolean>,
  status: Status | null | undefined,
): { failed: AttentionItem[]; fresh: AttentionItem[] } {
  const failed = attention(status).filter((i) => i.tone === "down" && i.destinationId !== undefined);
  const byId = new Map(failed.map((i) => [i.destinationId as DestinationId, i]));
  const fresh: AttentionItem[] = [];
  for (const d of status?.destinations ?? []) {
    const item = byId.get(d.id);
    if (item && seen.get(d.id) === false) fresh.push(item);
    seen.set(d.id, item !== undefined);
  }
  return { failed, fresh };
}

/* The opt-ins are per browser, so they live in localStorage, and are off until
 * set. Wrapped because Safari in private mode throws on any access. */
export type AlertPref = "sound" | "notify";

const prefKey = (pref: AlertPref) => `polyemesis.alerts.${pref}`;

export function alertPref(pref: AlertPref): boolean {
  try {
    return localStorage.getItem(prefKey(pref)) === "1";
  } catch {
    return false;
  }
}

export function setAlertPref(pref: AlertPref, on: boolean): void {
  try {
    if (on) localStorage.setItem(prefKey(pref), "1");
    else localStorage.removeItem(prefKey(pref));
  } catch {
    // Nothing to keep it in; the switch still holds for this page.
  }
}

let audio: AudioContext | null = null;

/** A short beep. A browser that has had no click on this page may refuse to
 *  play it; the on-screen notice does not depend on it. */
export function playAlertSound(): void {
  try {
    audio ??= new AudioContext();
    void audio.resume().catch(() => {});
    const tone = audio.createOscillator();
    const volume = audio.createGain();
    tone.frequency.value = 880;
    volume.gain.value = 0.2;
    tone.connect(volume);
    volume.connect(audio.destination);
    tone.start();
    tone.stop(audio.currentTime + 0.4);
  } catch {
    // No audio in this browser.
  }
}

export function notificationsSupported(): boolean {
  return typeof globalThis.Notification === "function";
}

export function showBrowserNotification(title: string, body: string): void {
  if (!notificationsSupported() || Notification.permission !== "granted") return;
  try {
    new Notification(title, { body });
  } catch {
    // Some mobile browsers allow permission and then refuse the constructor.
  }
}
