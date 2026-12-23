import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import type { DestStatus, StatusPayload } from "../src/model.js";
import { statusFeedback, type StatusFeedback } from "../src/status.js";
import { ADMIN, PAIRED, READ, golden, json, runtimeFor, surface, type Route } from "./fakeInstall.js";

// The Neo Infobar's Stream status action: line 1 is how many destinations are live of those switched
// on, line 2 the most serious problem, or the viewer total when there is none. Display only.

const dest = (id: number, over: Partial<DestStatus> = {}): DestStatus => ({
  id, name: `D${id}`, platform: "twitch", enabled: true, sourceId: 1, process: { state: "running" }, ...over,
});
const reconnecting = (id: number) => dest(id, { process: { state: "reconnecting" } });
const starting = (id: number) => dest(id, { process: { state: "starting" } });
const failed = (id: number, name = `D${id}`) =>
  dest(id, { name, process: { state: "failed", lastError: "rtmp://ingest/secret: I/O error" }, reason: { cause: "key_rejected" } });
const held = (id: number) =>
  dest(id, { process: { state: "failed" }, reason: { cause: "key_rejected", held: true } });

const lines = (destinations: DestStatus[], sourceId?: number) => {
  const f = statusFeedback({ destinations }, sourceId, undefined, "en");
  return [f.summary.value, f.detail.value];
};

describe("stream status lines", () => {
  it("counts live destinations out of those switched on", () => {
    expect(lines([dest(1), dest(2), dest(3), starting(4), dest(5, { enabled: false, process: null })])[0]).toBe("3 of 4 live");
  });

  it("says Off with nothing switched on", () => {
    expect(lines([dest(1, { enabled: false, process: null })])).toEqual(["Off", ""]);
    expect(lines([])).toEqual(["Off", ""]);
  });

  it("does not count a running destination as live until media has moved", () => {
    expect(lines([dest(1, { process: { state: "running", uptimeSec: 0 } })])).toEqual(["0 of 1 live", "D1: Starting"]);
  });

  it("counts a destination airing its delayed tail, and says why it is not live", () => {
    const tail = dest(1, { enabled: false, delay: { seconds: 30, phase: "draining" } });
    expect(lines([tail])).toEqual(["0 of 1 live", "D1: Airing delay tail"]);
  });

  it("never says Off while a stopped destination is still sending", () => {
    const stopping = dest(1, { enabled: false, transitioning: true });
    expect(lines([stopping, dest(2, { enabled: false, process: null })])).toEqual(["1 of 1 live", ""]);
    // Its process has ended and only the bookkeeping is left: nothing is being sent.
    expect(lines([dest(1, { enabled: false, transitioning: true, process: { state: "stopped" } })])).toEqual(["Off", ""]);
  });

  it("counts an emoji as two characters wide, so the cause still fits", () => {
    const f = statusFeedback({ destinations: [failed(1, "🎮🎮🎮🎮🎮🎮🎮🎮🎮🎮🎮🎮")] }, undefined, undefined, "en");
    expect(f.detail.value).toMatch(/^🎮{4,6}…: Key rejected$/u);
  });

  it("counts only the chosen programme's destinations", () => {
    expect(lines([dest(1), failed(2), dest(3, { sourceId: 2 })], 2)).toEqual(["1 of 1 live", ""]);
  });

  it("counts a YouTube pair once, and names its failed vertical half", () => {
    const pair = [
      dest(1, { name: "YT", youtubeVertical: { verticalId: 2, pairingConfirmed: true } }),
      dest(2, { verticalHalfOf: 1, error: "nope", process: { state: "failed" } }),
    ];
    expect(lines(pair)).toEqual(["1 of 1 live", "YT: Vertical half failed"]);
  });

  it("names the problem with its classified cause", () => {
    expect(lines([dest(1), failed(2, "Kick")])[1]).toBe("Kick: Key rejected");
  });

  it("says what a destination is doing while its cause is not known yet", () => {
    const unknown = { cause: "unknown" } as const;
    expect(lines([dest(1, { name: "Kick", process: { state: "reconnecting" }, reason: unknown })])[1]).toBe("Kick: Reconnecting");
    expect(lines([dest(1, { name: "Kick", process: { state: "failed" }, reason: unknown })])[1]).toBe("Kick: Failed");
  });

  it("ranks held or failed over reconnecting, and reconnecting over starting", () => {
    expect(lines([starting(1), reconnecting(2), failed(3)])[1]).toBe("D3: Key rejected");
    expect(lines([starting(1), reconnecting(2), held(3)])[1]).toBe("D3: Key rejected");
    expect(lines([starting(1), reconnecting(2)])[1]).toBe("D2: Reconnecting");
    expect(lines([dest(1), starting(2)])[1]).toBe("D2: Starting");
  });

  it("names a destination the server is holding", () => {
    const f = statusFeedback({ destinations: [dest(1, { process: null })], destinationHold: { code: "paused", reason: "paused" } }, undefined, undefined, "en");
    expect(f.detail.value).toBe("D1: Held");
  });

  it("names a dead backup beside a live primary", () => {
    expect(lines([dest(1, { backupProcess: { state: "failed" } })])[1]).toMatch(/^D1: .*[Bb]ackup/);
  });

  it("never shows a line of FFmpeg's log", () => {
    const noCause = dest(1, { process: { state: "failed", lastError: "rtmp://ingest/secret: I/O error" } });
    const out = JSON.stringify([
      statusFeedback({ destinations: [noCause] }, undefined, undefined, "en"),
      statusFeedback({ destinations: [failed(2)] }, undefined, undefined, "en"),
    ]);
    expect(out).not.toMatch(/secret|I\/O error/);
    expect(lines([noCause])[1]).toBe("D1: Failed");
  });

  it("shortens a long name and keeps the whole cause", () => {
    const [, line] = lines([failed(1, "The Very Long Name Of My Second Kick Channel")]);
    expect(line).toMatch(/^The Very.*…: Key rejected$/);
    expect(Array.from(line!).length).toBeLessThanOrEqual(32);
    const wide = lines([failed(1, "配信".repeat(20))])[1]!;
    expect(wide).toMatch(/…: Key rejected$/);
    expect(Array.from(wide).length).toBeLessThan(26);
  });

  it("makes the type smaller rather than cut a long cause", () => {
    const vertical = [
      dest(1, { name: "YouTube Haupt", youtubeVertical: { verticalId: 2, pairingConfirmed: true } }),
      dest(2, { verticalHalfOf: 1, error: "x" }),
    ];
    const f = statusFeedback({ destinations: vertical }, undefined, undefined, "de");
    expect(f.detail.value).toMatch(/: Vertikale Hälfte fehlgeschlagen$/);
    expect(f.detail.font.size).toBeLessThan(14);
  });

  it("shows the viewer total when nothing is wrong, worded like the Viewers action", () => {
    const at = (v: Parameters<typeof statusFeedback>[2]) => statusFeedback({ destinations: [dest(1)] }, undefined, v, "en").detail.value;
    expect(at({ enabled: true, onAir: true, total: 15, readings: [] })).toBe("Viewers: 15");
    expect(at({ enabled: true, onAir: true, total: 15, partial: true, readings: [] })).toBe("Viewers: Partial · 15");
    expect(at({ enabled: true, onAir: true, readings: [] })).toBe("Viewers: Not reported");
    expect(at({ enabled: true, onAir: false, readings: [] })).toBe("Viewers: Off air");
    expect(at({ enabled: false, onAir: false, readings: [] })).toBe("Viewers: Analytics off");
    expect(at(undefined)).toBe("");
  });
});

const STATUS: StatusPayload = { destinations: [dest(1), dest(2)] };
const LIVE = { enabled: true, onAir: true, total: 7, readings: [], points: [], intervalSeconds: 60 };
const ROUTES: Record<string, Route> = {
  "GET /api/v1/auth/connection": ADMIN,
  "GET /api/v1/status": json(200, STATUS),
  "GET /api/v1/analytics/live": json(200, LIVE),
};
const LAYOUT = "layouts/status.json";

function statusSurface(id = "n", settings = {}) {
  const calls: unknown[] = [];
  const s = surface(id, "status", settings);
  s.setLayout = async (path: string) => void calls.push(path);
  s.setFeedback = async (p: unknown) => void calls.push(p);
  const last = () => calls.at(-1) as StatusFeedback;
  return { s, calls, last };
}

async function deck(routes: Record<string, Route>, ...extra: ReturnType<typeof surface>[]) {
  const { rt, net } = runtimeFor(routes);
  rt.configure(PAIRED);
  await rt.verify();
  const n = statusSurface();
  for (const s of [n.s, ...extra]) rt.add(s);
  net.sent.length = 0;
  await rt.tick();
  return { rt, net, ...n };
}
const paths = (net: { sent: { method: string; url: URL }[] }) => net.sent.map((r) => `${r.method} ${r.url.pathname}`);

describe("stream status on the deck", () => {
  it("reads the status and the viewers once each, shared with a Viewers key, and only reads", async () => {
    const { rt, net, last } = await deck(ROUTES, surface("v", "viewers"), surface("d", "destination", { destinationId: 1 }));
    expect(paths(net)).toEqual(["GET /api/v1/status", "GET /api/v1/analytics/live"]);
    expect(last().summary.value).toBe("2 of 2 live");
    expect(last().detail.value).toBe("Viewers: 7");
    await rt.tick();
    await rt.tickMeters();
    expect(net.sent.every((r) => r.method === "GET")).toBe(true);
  });

  // The Infobar receives no presses, so a write could only come from a handler added to its class.
  it("has no press handler in the adapter", () => {
    const src = readFileSync(new URL("../src/plugin.ts", import.meta.url), "utf8");
    expect(src.slice(src.indexOf("class StatusInfobar")).split("\n}")[0]).not.toMatch(/\bon[A-Z]|press|rotate/);
  });

  it("does not ask for viewers on a read token", async () => {
    const { net, last } = await deck({ ...ROUTES, "GET /api/v1/auth/connection": READ });
    expect(paths(net)).toEqual(["GET /api/v1/status"]);
    expect(last().detail.value).toBe("");
  });

  it("works from the server's recorded status", async () => {
    const { last } = await deck({ ...ROUTES, "GET /api/v1/status": golden("status") });
    expect(last().summary.value).toMatch(/live|Off/);
  });

  it("says it is not paired, unreachable or refused, as keys do", async () => {
    const unpaired = statusSurface();
    const { rt } = runtimeFor({});
    rt.add(unpaired.s);
    await rt.tick();
    expect(unpaired.last().summary.value).toBe("Not paired");
    expect(unpaired.last().detail.value).toBe("");

    const down = await deck({ ...ROUTES, "GET /api/v1/status": () => new Error("down") });
    expect(down.last().summary.value).toBe("Unreachable");

    const refused = await deck({ ...ROUTES, "GET /api/v1/status": json(401, { error: "no" }) });
    expect(refused.last().summary.value).toBe("Token refused");
  });

  it("puts a server's own words on a key, never the network library's", async () => {
    const titleWhen = async (route: Route) => {
      const key = surface("d", "destination", { destinationId: 1 });
      await deck({ ...ROUTES, "GET /api/v1/status": route }, key);
      return key.titles.at(-1)!.replace(/\s+/g, " ");
    };
    expect(await titleWhen(() => new Error("connect ECONNREFUSED 127.0.0.1:8080"))).toBe("Unreachable");
    expect(await titleWhen(json(500, { error: "db locked" }))).toContain("db locked");
  });

  it("sets the layout before any feedback, on every appear, and repaints after it", async () => {
    const { rt, s, calls } = await deck(ROUTES);
    expect(calls[0]).toBe(LAYOUT);
    expect(calls).toHaveLength(2);
    await rt.tick();
    expect(calls).toHaveLength(2); // unchanged: not sent again
    rt.remove("n");
    rt.add(s);
    await rt.tick();
    expect(calls.slice(2)[0]).toBe(LAYOUT);
    expect(calls).toHaveLength(4);
  });

  it("reads and paints as it appears, without waiting for the clock", async () => {
    const { rt } = runtimeFor(ROUTES);
    rt.configure(PAIRED);
    await rt.verify();
    const n = statusSurface();
    rt.appear(n.s);
    await expect.poll(() => n.calls.length).toBe(2);
    expect(n.last().summary.value).toBe("2 of 2 live");
  });

  it("survives going off screen while it is being painted", async () => {
    const { rt } = runtimeFor(ROUTES);
    rt.configure(PAIRED);
    await rt.verify();
    const unhandled: unknown[] = [];
    const seen = (e: unknown) => void unhandled.push(e);
    process.on("unhandledRejection", seen);
    const n = statusSurface();
    let tried = 0;
    n.s.setFeedback = async () => {
      tried++;
      throw new Error("the action is gone");
    };
    rt.appear(n.s);
    await expect.poll(() => tried).toBe(1);
    await new Promise((r) => setTimeout(r, 20));
    process.off("unhandledRejection", seen);
    expect(unhandled).toEqual([]);
  });

  it("holds feedback back until the layout is set", async () => {
    const { rt } = runtimeFor({});
    const n = statusSurface();
    let done!: () => void;
    n.s.setLayout = () => new Promise<void>((r) => (done = r));
    rt.add(n.s);
    const tick = rt.tick();
    await new Promise((r) => setImmediate(r));
    expect(n.calls).toEqual([]);
    done();
    await tick;
    expect(n.calls).toHaveLength(1);
  });
});

describe("stream status layout", () => {
  const layout = JSON.parse(
    readFileSync(new URL(`../com.polyemesis.streamdeck.sdPlugin/${LAYOUT}`, import.meta.url), "utf8"),
  ) as { controller: string; items: { key: string; type: string; rect: [number, number, number, number] }[] };

  it("is a Neo layout whose keys are the ones the code sends", () => {
    expect(layout.controller).toBe("Neo");
    const sent = statusFeedback({ destinations: [] }, undefined, undefined, "en");
    expect(layout.items.map((i) => i.key).sort()).toEqual(Object.keys(sent).sort());
    expect(layout.items.map((i) => i.key)).not.toContain("title");
  });

  it("keeps every item inside 232 x 50 with none overlapping", () => {
    const rects = layout.items.map((i) => i.rect);
    for (const [x, y, w, h] of rects) {
      expect(x >= 0 && y >= 0 && w > 0 && h > 0 && x + w <= 232 && y + h <= 50).toBe(true);
    }
    for (const [i, a] of rects.entries()) {
      for (const b of rects.slice(i + 1)) {
        expect(a[0] < b[0] + b[2] && b[0] < a[0] + a[2] && a[1] < b[1] + b[3] && b[1] < a[1] + a[3]).toBe(false);
      }
    }
  });
});
