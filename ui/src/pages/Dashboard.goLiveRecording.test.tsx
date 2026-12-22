// @vitest-environment jsdom

/* THE GO LIVE SHEET SAYS WHEN THE BROADCAST WILL NOT BE RECORDED.
 *
 * Recording is off by default and stays off unless the operator turns it on.
 * The sheet is the last thing read before a start, so it says so there, with a
 * switch that saves through the ordinary PUT /settings. Rendered as the whole
 * Dashboard so it fails if the sheet is not wired to the settings. */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";

import { Dashboard } from "./Dashboard";
import { LiveDataContext, type LiveData } from "@/hooks/useLiveData";
import { translate } from "@/lib/i18n";
import type { Status } from "@/lib/types";

const originalFetch = globalThis.fetch;

const status = {
  renditions: [],
  destinations: [
    {
      id: 1, name: "Twitch", platform: "twitch", kind: "rtmp", enabled: false, sourceId: 1,
      summary: "", tracks: null, filterComplex: "", normalization: "off", warnings: null,
    },
  ],
  relay: { port: 0, subscribers: [], rxPackets: 0, rxBytes: 0, txPackets: 0, dropped: 0, tsPackets: 0, tsLost: 0, discontinuities: 0, lossPercent: 0 },
  source: { id: 1, name: "Main", probed: true, tracks: [] },
} as unknown as Status;

const live = {
  programme: 1,
  programmeKnown: true,
  programmes: [{ id: 1, name: "Main" }],
  connected: true,
  snapshotKnown: true,
  status,
  source: { id: 1, name: "Main", probed: true, tracks: [] },
  levels: null,
  system: null,
  bitrate: [],
  logs: [],
} as unknown as LiveData;

let recordingEnabled = false;
let putFails = false;
let puts: unknown[] = [];

const settings = () => ({
  version: "v1",
  preview: { enabled: false },
  meters: { enabled: false },
  failover: { enabled: false },
  recording: { enabled: recordingEnabled, maxGb: 50 },
});

beforeEach(() => {
  if (!Element.prototype.scrollTo) Element.prototype.scrollTo = () => {};
  recordingEnabled = false;
  putFails = false;
  puts = [];
  const routes: Record<string, unknown> = {
    "/api/v1/system": { ingestUrl: "rtmp://box/live", ffmpeg: { hasLibsrt: true } },
    "/api/v1/setup": { needsSetup: false, minPasswordChars: 8, sources: 1 },
    "/api/v1/sources": [{ id: 1, name: "Main" }],
    "/api/v1/metadata": { targets: [] },
    "/api/v1/metadata/broadcast-window": { accounts: [] },
    "/api/v1/destinations/stop-impact": { destinations: 0, youtubeBroadcasts: 0 },
  };
  globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input).split("?")[0];
    let code = 200;
    let body: unknown = routes[path] ?? {};
    if (path === "/api/v1/settings") {
      if (init?.method === "PUT") {
        puts.push(JSON.parse(String(init.body)));
        if (putFails) {
          code = 500;
          body = { error: "disk says no" };
        } else {
          recordingEnabled = true;
          body = settings();
        }
      } else {
        body = settings();
      }
    }
    return {
      ok: code < 300,
      status: code,
      headers: new Headers({ "Content-Type": "application/json" }),
      text: async () => JSON.stringify(body),
    } as unknown as Response;
  }) as unknown as typeof fetch;
});

afterEach(() => {
  globalThis.fetch = originalFetch;
  cleanup();
});

async function openSheet() {
  render(
    <MemoryRouter>
      <LiveDataContext.Provider value={live}>
        <Dashboard />
      </LiveDataContext.Provider>
    </MemoryRouter>,
  );
  const openers = await screen.findAllByRole("button", { name: new RegExp(translate("en", "golive.title")) });
  fireEvent.click(openers.find((b) => !b.closest('[data-testid="on-air-bar"]')) as HTMLElement);
  return screen.findByRole("dialog");
}

describe("Go live sheet and recording", () => {
  it("says recording is off and turns it on through the settings save", async () => {
    const dialog = await openSheet();
    await within(dialog).findByText(translate("en", "golive.recordingOff"));
    expect(puts).toHaveLength(0);
    const toggle = within(dialog).getByRole("switch", { name: translate("en", "golive.recordingTurnOn") });
    expect(toggle.getAttribute("aria-checked")).toBe("false");

    fireEvent.click(toggle);

    await within(dialog).findByText(translate("en", "golive.recordingOn"));
    expect(puts).toEqual([{ ...settings(), recording: { enabled: true, maxGb: 50 } }]);
  });

  it("says nothing when recording is already on", async () => {
    recordingEnabled = true;
    const dialog = await openSheet();
    await new Promise((r) => setTimeout(r, 0));
    expect(within(dialog).queryByText(translate("en", "golive.recordingOff"))).toBeNull();
    expect(within(dialog).queryByRole("switch")).toBeNull();
  });

  it("shows why when the save fails, and leaves the switch off", async () => {
    putFails = true;
    const dialog = await openSheet();
    await within(dialog).findByText(translate("en", "golive.recordingOff"));
    fireEvent.click(within(dialog).getByRole("switch"));
    await waitFor(() => expect(within(dialog).getByRole("alert").textContent).toContain("disk says no"));
    expect(within(dialog).getByRole("switch").getAttribute("aria-checked")).toBe("false");
  });
});
