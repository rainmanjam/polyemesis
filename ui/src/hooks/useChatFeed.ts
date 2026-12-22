import { useCallback, useEffect, useSyncExternalStore } from "react";
import { api } from "@/lib/api";
import { liveSocketUrl } from "@/lib/liveSocket";
import { useLiveData } from "@/hooks/useLiveData";
import type {
  ChatLimit,
  ChatMessage,
  ChatPlatform,
  ChatRetraction,
  ChatStats,
  ChatStatus,
} from "@/lib/types";

/* ===========================================================================
   One socket for the whole app, refcounted, so mounting the dashboard panel and
   the chat page at once costs one connection rather than two. It is deliberately
   separate from useLiveData: chat is the only consumer of these two event types,
   and a page that never opens the pane should not pay to buffer its messages.

   The store is module state rather than a context because the refcount is the
   point -- two unrelated components mount and unmount independently, and a
   provider high enough to serve both would hold the socket open for pages that
   never show chat.
   =========================================================================== */

/** How many messages the browser keeps. The server bounds its own ring and its
 *  table; this bounds the DOM so a twelve-hour stream does not end with fifty
 *  thousand nodes on the page. */
const CLIENT_LIMIT = 600;

interface FeedState {
  connected: boolean;
  loading: boolean;
  /** False when the server has no chat hub wired at all. Distinct from an empty
   *  `statuses`, which means a hub is running with nothing attached. */
  configured: boolean;
  /** The scrollback came out of the database rather than a live connection. */
  stored: boolean;
  statuses: ChatStatus[];
  limits: ChatLimit[];
  messages: ChatMessage[];
  /** The hub's own counters. Only the overview carries them, so this is a
   *  snapshot from the last load rather than a live figure — the diagnostics
   *  block it feeds is refreshed by the reload button, not by every message. */
  stats: ChatStats | null;
  error: string;
  /** A socket frame arrived that could not be parsed as JSON and was dropped
   *  (#13/#21). `connected` cannot say this -- the socket stays open, so a
   *  chat message, a state update or a retraction just silently never
   *  landed. Sticky for the same reason LiveData.frameError is: forgetting it
   *  the moment the next frame parses cleanly would hide the one message that
   *  did not. */
  frameError: boolean;
}

const EMPTY: FeedState = {
  connected: false,
  loading: true,
  configured: false,
  stored: false,
  statuses: [],
  limits: [],
  messages: [],
  stats: null,
  error: "",
  frameError: false,
};

let feed: FeedState = EMPTY;
const listeners = new Set<() => void>();
let refs = 0;
let socket: WebSocket | null = null;
let retries = 0;
let reconnectTimer: number | undefined;
/** Which programme the socket is opened for. `undefined` is "not answered
 *  yet" and opens nothing: /api/v1/ws refuses an unnamed upgrade on a
 *  multi-source install, and an unnamed socket opened in that window is how
 *  this feed used to sit on "socket offline" for the life of the tab. `null`
 *  is the answered "this install has no sources", which the route accepts. */
let programme: number | null | undefined;
/** Dedupe across the socket and the initial fetch: the two overlap by exactly
 *  the messages that arrived while the fetch was in flight. */
let seen = new Set<string>();
/** True once this feed's socket has opened, so the next open is a reconnect. */
let opened = false;
/** Only the newest history read is applied: an older one answering late would
 *  put back what a newer one dropped. */
let loadGen = 0;
/** Removals that happen while a history read is in flight. The answer may have
 *  been built before them, so they are applied to it as well. */
const inFlight = new Set<Array<(m: ChatMessage) => boolean>>();

function noteRemoval(doomed: (m: ChatMessage) => boolean) {
  inFlight.forEach((removals) => removals.push(doomed));
}

function emit(patch: Partial<FeedState>) {
  feed = { ...feed, ...patch };
  listeners.forEach((l) => l());
}

/** One message's identity across a platform, an account and an id.
 *
 *  NUL as the separator rather than a colon or a space, because none of the
 *  three fields can contain it. An id containing the separator could otherwise
 *  collide with a different account's message, and a collision here does not
 *  throw -- it makes a real message silently vanish from the scrollback as a
 *  duplicate.
 *
 *  Written as the \u0000 ESCAPE and not as a raw NUL byte, which is what this
 *  file used to hold. git decides a file is binary by looking for a NUL in the
 *  first 8000 bytes, so a literal one here makes this source unreviewable --
 *  no diff, no blame, "Bin 0 -> 7031 bytes" in the commit. The escape is the
 *  same string at runtime and keeps the file ASCII.
 *
 *  Exported because the timeline keys its React rows off the same identity. Two
 *  definitions of "the same message" is how a list starts re-mounting rows. */
export const messageKey = (m: ChatMessage) =>
  `${m.platform}\u0000${m.account ?? ""}\u0000${m.id}`;

function appendMessage(m: ChatMessage) {
  const key = messageKey(m);
  if (seen.has(key)) return;
  seen.add(key);
  const next = [...feed.messages, m];
  emit({ messages: next.length > CLIENT_LIMIT ? next.slice(next.length - CLIENT_LIMIT) : next });
}

/** Drop one message locally after the platform accepted a delete. The platform
 *  is the authority; this only keeps our copy from outliving it on screen. */
function forgetMessage(m: { platform: ChatPlatform; account?: string; id: string }) {
  const key = `${m.platform}\u0000${m.account ?? ""}\u0000${m.id}`;
  seen.delete(key);
  noteRemoval((x) => messageKey(x) === key);
  emit({ messages: feed.messages.filter((x) => messageKey(x) !== key) });
}

/** Apply a retraction pushed by the server.
 *
 *  This is what makes "use the platform's dashboard" a coherent instruction. A
 *  moderator deletes on Twitch, Twitch tells the server, the server tells us,
 *  and the message leaves this pane — and anything mirroring it — instead of
 *  sitting there until the scrollback ages out.
 *
 *  Two rules are applied, not one. The id list covers what the server was
 *  holding; authorId covers everything else that author said, because this
 *  browser's buffer can outlive the server's history ring and a timeout that
 *  half-applied would be worse than one that did not apply at all. */
function applyRetraction(r: ChatRetraction) {
  if (!r?.platform) return;
  const ids = new Set(r.messageIds ?? []);
  const sameSource = (m: ChatMessage) =>
    m.platform === r.platform && (m.account ?? "") === (r.account ?? "");

  const doomed = (m: ChatMessage) => {
    if (!sameSource(m)) return false;
    if (r.all) return true;
    if (r.authorId && m.author.id === r.authorId) return true;
    return ids.has(m.id);
  };

  noteRemoval(doomed);
  const kept = feed.messages.filter((m) => !doomed(m));
  if (kept.length === feed.messages.length) return;

  // The seen-keys of removed messages are deliberately NOT released. If the
  // platform re-sends something it has already told us to delete, that is the
  // platform contradicting itself, and re-showing a deleted message on the
  // strength of it is the failure this whole path exists to prevent.
  emit({ messages: kept });
}

/** Read the scrollback. With `replace`, rows already on screen are dropped
 *  unless the answer still holds them or they arrived while it was being read:
 *  after a dropped socket, a row the server no longer has was removed. */
async function loadHistory(replace = false) {
  const gen = ++loadGen;
  const stale = new Set(replace ? feed.messages.map(messageKey) : []);
  const removals: Array<(m: ChatMessage) => boolean> = [];
  inFlight.add(removals);
  try {
    const view = await api.chatOverview(CLIENT_LIMIT);
    if (gen !== loadGen) return;
    const history = view.messages.filter((m) => !removals.some((doomed) => doomed(m)));
    seen = new Set(history.map(messageKey));
    // Anything the socket delivered while this was in flight is kept: the
    // fetch is the floor of the scrollback, not the whole of it.
    const live = feed.messages.filter((m) => !seen.has(messageKey(m)) && !stale.has(messageKey(m)));
    live.forEach((m) => seen.add(messageKey(m)));
    emit({
      loading: false,
      error: "",
      configured: view.configured,
      stored: view.stored ?? false,
      statuses: view.statuses ?? [],
      limits: view.limits ?? [],
      stats: view.stats ?? null,
      messages: [...history, ...live].slice(-CLIENT_LIMIT),
    });
  } catch (err) {
    if (gen !== loadGen) return;
    emit({
      loading: false,
      error: err instanceof Error ? err.message : "Could not load chat.",
    });
  } finally {
    inFlight.delete(removals);
  }
}

function openSocket() {
  if (socket || refs === 0 || programme === undefined) return;
  const ws = new WebSocket(liveSocketUrl(programme));
  socket = ws;

  // Every handler first asks whether this is still THE socket. A socket
  // retired by a programme switch closes asynchronously, and its onclose would
  // otherwise null out the slot while the replacement is still open, report
  // the feed offline, and schedule a reconnect that opens a THIRD socket beside
  // the live one -- two feeds, and every message delivered twice. The socket
  // it leaks is never closed, because nothing holds a reference to it.
  ws.onopen = () => {
    if (socket !== ws) return;
    retries = 0;
    emit({ connected: true });
    // Messages and deletions sent while the socket was down never arrived.
    if (opened) void loadHistory(true);
    opened = true;
  };
  ws.onmessage = (ev) => {
    if (socket !== ws) return;
    let msg: { type: string; data: unknown };
    try {
      msg = JSON.parse(ev.data as string) as { type: string; data: unknown };
    } catch {
      // See LiveDataProvider.tsx's identical guard: `connected` stays true
      // and nothing else notices a dropped chat/state/retraction frame unless
      // something says so here.
      emit({ frameError: true });
      return;
    }
    if (msg.type === "chat") {
      appendMessage(msg.data as ChatMessage);
    } else if (msg.type === "chatState") {
      // A state event is proof a hub exists, whatever the last overview said.
      emit({ statuses: (msg.data as ChatStatus[]) ?? [], configured: true, stored: false });
    } else if (msg.type === "chatRetract") {
      applyRetraction(msg.data as ChatRetraction);
    }
  };
  ws.onclose = () => {
    if (socket !== ws) return;
    socket = null;
    emit({ connected: false });
    if (refs === 0) return;
    // Same backoff shape the rest of the app uses, so a restarting server is
    // not hammered by every open tab.
    const delay = Math.min(1000 * 2 ** retries, 15000);
    retries++;
    reconnectTimer = window.setTimeout(openSocket, delay);
  };
  ws.onerror = () => ws.close();
}

function acquire() {
  refs++;
  if (refs === 1) {
    feed = { ...EMPTY };
    seen = new Set();
    opened = false;
    openSocket();
    void loadHistory();
  }
}

/** Point the socket at a programme, reopening it if it was aimed elsewhere. */
function aim(next: number | null) {
  if (programme === next) return;
  programme = next;
  window.clearTimeout(reconnectTimer);
  retries = 0;
  const ws = socket;
  socket = null;
  if (ws) {
    ws.close();
    emit({ connected: false });
  }
  openSocket();
}

function release() {
  refs--;
  if (refs > 0) return;
  window.clearTimeout(reconnectTimer);
  const ws = socket;
  socket = null;
  // Forgotten with the socket: the next mount waits for its own answer rather
  // than reopening on whatever programme the last one was looking at.
  programme = undefined;
  ws?.close();
}

function subscribe(l: () => void) {
  listeners.add(l);
  return () => listeners.delete(l);
}

/** The shared chat feed. Refcounted: the first component to mount opens the
 *  socket, the last to unmount closes it. */
export function useChatFeed() {
  // The programme comes from LiveDataProvider's one resolution rule, not a
  // second one computed here -- two rules is how two panes come to describe
  // different shows.
  const { programme: current, programmeKnown } = useLiveData();
  useEffect(() => {
    acquire();
    return release;
  }, []);
  useEffect(() => {
    if (programmeKnown) aim(current);
  }, [programmeKnown, current]);
  const state = useSyncExternalStore(subscribe, () => feed);

  const reload = useCallback(() => {
    emit({ loading: true });
    return loadHistory();
  }, []);

  const remove = useCallback(async (m: ChatMessage) => {
    // The button is offered for every message on every platform. Whether a
    // platform supports deletion is the platform's answer to give, and hiding
    // the action on a guess would silently remove a moderator's only tool the
    // day a platform gains the capability.
    await api.deleteChatMessage({ platform: m.platform, account: m.account, id: m.id });
    forgetMessage(m);
  }, []);

  return { ...state, reload, remove };
}
