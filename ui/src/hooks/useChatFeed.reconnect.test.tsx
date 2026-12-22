// @vitest-environment jsdom

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";

import type { ReactNode } from "react";

import { LiveDataContext, type LiveData } from "@/hooks/useLiveData";
import { useChatFeed } from "./useChatFeed";

/* A dropped socket misses messages and deletions. After it reconnects the
 * history is read again and REPLACES the old rows, so what was removed while
 * we were away leaves the pane. */

const live = { programme: 1, programmeKnown: true } as LiveData;
const wrapper = ({ children }: { children: ReactNode }) => (
  <LiveDataContext.Provider value={live}>{children}</LiveDataContext.Provider>
);

const chatOverview = vi.hoisted(() => vi.fn());

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return { ...actual, api: { ...actual.api, chatOverview: () => chatOverview() } };
});

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  onopen: (() => void) | null = null;
  onclose: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  constructor() {
    FakeWebSocket.instances.push(this);
  }
  close() {}
  send(type: string, data: unknown) {
    act(() => this.onmessage?.({ data: JSON.stringify({ type, data }) }));
  }
}

const msg = (id: string) => ({ platform: "twitch", id, author: { id: "u-" + id, name: id }, text: id });
const view = (...ids: string[]) => ({
  configured: true,
  stored: false,
  statuses: [],
  limits: [],
  stats: null,
  messages: ids.map(msg),
});

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.stubGlobal("WebSocket", FakeWebSocket);
  chatOverview.mockReset();
});
afterEach(() => {
  cleanup();
  FakeWebSocket.instances = [];
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

async function dropAndReconnect() {
  act(() => FakeWebSocket.instances[0].onclose?.());
  await act(() => vi.advanceTimersByTimeAsync(1000));
  expect(FakeWebSocket.instances).toHaveLength(2);
  act(() => FakeWebSocket.instances[1].onopen?.());
  return FakeWebSocket.instances[1];
}

async function start() {
  chatOverview.mockResolvedValueOnce(view("kept", "removed"));
  const hook = renderHook(() => useChatFeed(), { wrapper });
  await waitFor(() => expect(hook.result.current.messages).toHaveLength(2));
  act(() => FakeWebSocket.instances[0].onopen?.());
  return { ...hook, ids: () => hook.result.current.messages.map((m) => m.id) };
}

describe("useChatFeed, after a dropped socket reconnects", () => {
  it("reloads history, dropping removed rows and keeping what arrives meanwhile", async () => {
    const { ids } = await start();
    let deliver: (v: unknown) => void = () => {};
    chatOverview.mockReturnValueOnce(new Promise((r) => (deliver = r)));
    const ws = await dropAndReconnect();
    ws.send("chat", msg("during"));
    await act(async () => deliver(view("kept", "missed")));
    expect(ids()).toEqual(["kept", "missed", "during"]);
  });

  it("applies a deletion that arrives while the history is being read", async () => {
    const { ids } = await start();
    let deliver: (v: unknown) => void = () => {};
    chatOverview.mockReturnValueOnce(new Promise((r) => (deliver = r)));
    const ws = await dropAndReconnect();
    ws.send("chatRetract", { platform: "twitch", messageIds: ["removed"] });
    await act(async () => deliver(view("kept", "removed")));
    expect(ids()).toEqual(["kept"]);
  });
});
