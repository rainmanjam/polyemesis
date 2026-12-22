// @vitest-environment jsdom

/* A DESTINATION THAT NEWLY FAILS IS ANNOUNCED ON EVERY PAGE.
 *
 * The status frames are built the way LiveDataProvider builds them: each frame
 * describes one programme and is folded into the install-wide list through
 * mergeStatusDestinations. That fold is why "first load" cannot mean "first
 * frame": the second programme's destinations arrive one frame later. */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";

import { AppLayout } from "./AppLayout";
import { BrowserAlertsCard } from "./BrowserAlertsCard";
import { api } from "@/lib/api";
import { mergeStatusDestinations } from "@/lib/dashboardFacts";
import { translate } from "@/lib/i18n";
import type { Status, VersionInfo } from "@/lib/types";

let status: Status | null = null;

vi.mock("@/hooks/useLiveData", () => ({
  useLiveData: () => ({
    status,
    connected: true,
    frameError: false,
    source: null,
    bitrate: [],
    levels: null,
    system: null,
    logs: [],
    programme: null,
    programmeKnown: true,
    snapshotKnown: true,
    sourceCount: 0,
    programmes: [],
    selectProgramme: () => {},
    recordingsRevision: 0,
  }),
  useIngestLive: () => false,
}));

type State = "running" | "starting" | "failed";

const dest = (id: number, sourceId: number, state: State) => ({
  id,
  sourceId,
  name: `Dest ${id}`,
  platform: "twitch",
  kind: "rtmp",
  enabled: true,
  process: { state, restarts: 0, progress: { outTimeMs: 4000 } },
});

/** One engine's frame, folded as the provider folds it. */
function frame(sourceId: number, ...rows: ReturnType<typeof dest>[]) {
  const incoming = { source: { id: sourceId }, destinations: rows, renditions: [] } as unknown as Status;
  status = { ...incoming, destinations: mergeStatusDestinations(status, incoming) as Status["destinations"] };
}

const notices: { title: string; body?: string }[] = [];
let beeps = 0;
let permission: NotificationPermission = "default";
const requestPermission = vi.fn(async (): Promise<NotificationPermission> => {
  permission = "granted";
  return permission;
});

class FakeNotification {
  static get permission() {
    return permission;
  }
  static requestPermission = requestPermission;
  constructor(title: string, opts?: { body?: string }) {
    notices.push({ title, body: opts?.body });
  }
}

class FakeAudioContext {
  currentTime = 0;
  destination = {};
  resume = async () => {};
  createOscillator = () => ({
    frequency: { value: 0 },
    connect: () => {},
    start: () => {
      beeps++;
    },
    stop: () => {},
  });
  createGain = () => ({ gain: { value: 0 }, connect: () => {} });
}

beforeEach(() => {
  status = null;
  notices.length = 0;
  beeps = 0;
  permission = "default";
  requestPermission.mockClear();
  localStorage.clear();
  document.title = "polyemesis";
  vi.stubGlobal("Notification", FakeNotification);
  vi.stubGlobal("AudioContext", FakeAudioContext);
  vi.spyOn(api, "version").mockResolvedValue({
    version: "v0.9.0",
    updateAvailable: false,
    comparable: true,
    checkedAt: "2026-09-02T00:00:00Z",
  } as VersionInfo);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const shell = () => (
  <MemoryRouter>
    <AppLayout username="admin" onSignOut={() => {}} />
  </MemoryRouter>
);

function mount() {
  const view = render(shell());
  return (...frames: (() => void)[]) => {
    for (const apply of frames) {
      apply();
      view.rerender(shell());
    }
  };
}

const notice = () => screen.queryByTestId("failure-alert");
const text = (names: string) => translate("en", "failAlert.failed", { names });

describe("failure alerts in the shell", () => {
  it("keeps a live region mounted and empty while nothing has failed", () => {
    mount();
    expect(screen.getByTestId("failure-alert-region").getAttribute("role")).toBe("alert");
    expect(notice()).toBeNull();
  });

  it("says nothing about what was already failed when the page loaded", () => {
    const send = mount();
    send(
      () => frame(1, dest(1, 1, "failed")),
      () => frame(2, dest(2, 2, "failed")),
      () => frame(1, dest(1, 1, "failed")),
    );
    expect(notice()).toBeNull();
    expect(document.title).toBe("polyemesis");
  });

  it("announces a new failure in the notice and the tab title, then clears on recovery", () => {
    const send = mount();
    send(
      () => frame(1, dest(1, 1, "running")),
      () => frame(1, dest(1, 1, "failed")),
    );
    expect(notice()?.textContent).toContain(text("Dest 1"));
    expect(document.title).toBe("(!) polyemesis");
    // Off by default: no sound, no browser notification.
    expect(beeps).toBe(0);
    expect(notices).toHaveLength(0);

    send(() => frame(1, dest(1, 1, "running")));
    expect(notice()).toBeNull();
    expect(document.title).toBe("polyemesis");
  });

  it("notifies once per failure, not on each update or after a dropped socket", () => {
    localStorage.setItem("polyemesis.alerts.sound", "1");
    localStorage.setItem("polyemesis.alerts.notify", "1");
    permission = "granted";
    const send = mount();
    send(
      () => frame(1, dest(1, 1, "running")),
      () => frame(1, dest(1, 1, "failed")),
      () => frame(1, dest(1, 1, "failed")),
      () => frame(2, dest(2, 2, "running")),
      () => {
        status = null;
      },
      () => frame(1, dest(1, 1, "failed")),
    );
    expect(beeps).toBe(1);
    expect(notices).toEqual([{ title: translate("en", "failAlert.title"), body: "Dest 1" }]);

    // A retry that fails again is a new failure.
    send(
      () => frame(1, dest(1, 1, "starting")),
      () => frame(1, dest(1, 1, "failed")),
    );
    expect(beeps).toBe(2);
    expect(notices).toHaveLength(2);
  });

  /* Switching programme re-reads status over REST and replaces the list with
   * one programme's rows until the next frames arrive. An absent row has not
   * recovered. */
  it("keeps the notice while the list only covers another programme, and drops a deleted destination", () => {
    const send = mount();
    send(
      () => frame(1, dest(1, 1, "running")),
      () => frame(1, dest(1, 1, "failed")),
      () => {
        status = { source: { id: 2 }, destinations: [dest(2, 2, "running")], renditions: [] } as unknown as Status;
      },
    );
    expect(notice()?.textContent).toContain(text("Dest 1"));
    // Its own programme no longer lists it: it was deleted.
    send(() => frame(1));
    expect(notice()).toBeNull();
  });

  it("can be dismissed", () => {
    const send = mount();
    send(
      () => frame(1, dest(1, 1, "running")),
      () => frame(1, dest(1, 1, "failed")),
    );
    fireEvent.click(screen.getByRole("button", { name: translate("en", "failAlert.dismiss") }));
    expect(notice()).toBeNull();
    expect(document.title).toBe("polyemesis");
  });
});

describe("the browser alert opt-ins", () => {
  const toggle = (key: "failAlert.sound" | "failAlert.notify") =>
    screen.getByRole("switch", { name: translate("en", key) });

  it("starts off and asks permission only on the operator's click", async () => {
    render(<BrowserAlertsCard />);
    expect(toggle("failAlert.sound").getAttribute("aria-checked")).toBe("false");
    expect(toggle("failAlert.notify").getAttribute("aria-checked")).toBe("false");
    expect(requestPermission).not.toHaveBeenCalled();

    fireEvent.click(toggle("failAlert.notify"));
    await waitFor(() => expect(toggle("failAlert.notify").getAttribute("aria-checked")).toBe("true"));
    expect(requestPermission).toHaveBeenCalledTimes(1);
    expect(localStorage.getItem("polyemesis.alerts.notify")).toBe("1");
  });

  it("says so when the browser has blocked notifications", async () => {
    requestPermission.mockImplementationOnce(async () => {
      permission = "denied";
      return permission;
    });
    render(<BrowserAlertsCard />);
    fireEvent.click(toggle("failAlert.notify"));
    await screen.findByText(translate("en", "failAlert.blocked"));
    expect(toggle("failAlert.notify").getAttribute("aria-checked")).toBe("false");
  });

  it("disables the notification switch where the browser has none", () => {
    vi.stubGlobal("Notification", undefined);
    render(<BrowserAlertsCard />);
    expect((toggle("failAlert.notify") as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(translate("en", "failAlert.unsupported"))).toBeTruthy();
  });
});
