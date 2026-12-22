// @vitest-environment jsdom

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";

/* THE CONTROL THAT STOPS THE SERVER CHOOSING A PROGRAMME FOR YOU.
 *
 * db.CreateDestination used to fill an omitted source_id with the first source.
 * On a one-source install that is the only possible answer; on an install with
 * several it attached a destination to a programme nobody picked and nothing on
 * screen said which. The server now refuses, and this picker is how an operator
 * answers.
 *
 * THE ASSERTION THAT MATTERS IS THE ONE ABOUT NOTHING BEING SELECTED. A picker
 * that defaulted to the first programme would look like a working control and
 * reproduce the exact bug it was built to remove — a choice made by the machine,
 * wearing the costume of a choice made by a person. destinationSource.test.ts
 * pins that decision as a function; this pins that the dialog actually renders
 * it, which is the half a pure-function test cannot reach.
 *
 * jsdom, because the starting value is applied by an effect that waits for the
 * source list to arrive, and renderToStaticMarkup runs no effects.
 */

const listSources = vi.fn();
const createDestination = vi.fn();

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return {
    ...actual,
    api: {
      ...actual.api,
      listSources: () => listSources(),
      listAccounts: () => Promise.resolve([]),
      listRenditions: () => Promise.resolve([]),
      listPlatformPresets: () => Promise.resolve([]),
      services: () => Promise.resolve({}),
      createDestination: (body: unknown) => createDestination(body),
    },
  };
});

import { DestinationDialog } from "./DestinationDialog";
import en from "@/lib/i18n/en.json";

// Radix's Select needs these, which jsdom does not provide.
beforeAll(() => {
  window.HTMLElement.prototype.hasPointerCapture = () => false;
  window.HTMLElement.prototype.releasePointerCapture = () => {};
  window.HTMLElement.prototype.setPointerCapture = () => {};
  window.HTMLElement.prototype.scrollIntoView = () => {};
});

const two = [
  { id: 1, name: "Main", publishUrls: {}, isDefault: true },
  { id: 2, name: "Studio B", publishUrls: {}, isDefault: false },
];

function open(sources: unknown[], destination: unknown = null) {
  listSources.mockResolvedValue(sources);
  return render(
    <DestinationDialog
      open
      onOpenChange={() => {}}
      destination={destination as never}
      onSaved={() => {}}
    />,
    { wrapper: MemoryRouter },
  );
}

/** A stored destination, for the EDIT path. */
const saved = (sourceId: number) => ({
  id: 9,
  name: "Twitch",
  kind: "rtmp",
  platform: "custom",
  url: "rtmp://example.invalid/live",
  streamKey: "k",
  sourceId,
});

describe("the destination dialog's programme picker", () => {
  beforeEach(() => listSources.mockReset());
  afterEach(cleanup);

  it("asks which programme when there is more than one", async () => {
    open(two);
    await waitFor(() => expect(screen.getByTestId("source-picker")).toBeTruthy());
  });

  it("does not ask when there is only one, because the answer is not a choice", async () => {
    // DestinationDialog already rules this out for the multitrack switch:
    // "offering it elsewhere would be a control that cannot do anything."
    open([two[0]]);
    await waitFor(() => expect(screen.queryByText(/Name/i)).toBeTruthy());
    expect(screen.queryByTestId("source-picker")).toBeNull();
  });

  it("starts on nothing, so the first programme is not chosen by default", async () => {
    open(two);
    const trigger = await waitFor(() => screen.getByTestId("source-picker"));
    // A Radix trigger shows its placeholder while no value is set. If this ever
    // reads "Main", the machine has made the choice again.
    expect(trigger.textContent).not.toContain("Main");
    expect(trigger.textContent).not.toContain("Studio B");
  });

  it("says why the save is unavailable, next to the control", async () => {
    // DESIGN-SYSTEM.md: "A disabled control says why, next to itself. Never a
    // bare disabled state." Without this the save button is simply dead and the
    // reason is several fields away.
    open(two);
    await waitFor(() => expect(screen.getByTestId("source-picker")).toBeTruthy());
    expect(screen.getByText(/which programme/i)).toBeTruthy();
  });

  it("opens an existing destination on ITS programme, not the first", async () => {
    // The edit path, which the create tests above never reach. Opening a
    // destination that carries Studio B while showing Main would be an offer to
    // move it that nobody made -- and the operator would have to notice the
    // difference to decline it.
    open(two, saved(2));
    const trigger = await waitFor(() => screen.getByTestId("source-picker"));
    await waitFor(() => expect(trigger.textContent).toContain("Studio B"));
    expect(trigger.textContent).not.toContain("Main");
  });

  it("opens a new destination on the programme the operator came from, when one is passed in", async () => {
    // A30. The Sources card's "Add destination" used to link to Dashboard with
    // no source carried over, so the operator picked the same programme again.
    // Passing the card's source in opens the dialog already on it. Nothing is
    // chosen for the operator; the source they were looking at is the answer.
    listSources.mockResolvedValue(two);
    render(
      <DestinationDialog
        open
        onOpenChange={() => {}}
        destination={null}
        initialSourceId="2"
        onSaved={() => {}}
      />,
      { wrapper: MemoryRouter },
    );
    const trigger = await waitFor(() => screen.getByTestId("source-picker"));
    await waitFor(() => expect(trigger.textContent).toContain("Studio B"));
    expect(screen.queryByText(/which programme/i)).toBeNull();
  });

  it("does not nag about a choice already made", async () => {
    // The "which programme" line is guidance for an unanswered question. On a
    // destination that already names one it is noise, and DESIGN-SYSTEM.md puts
    // the reason next to the disabled control precisely so it disappears when
    // the control is no longer blocking.
    open(two, saved(2));
    await waitFor(() => expect(screen.getByTestId("source-picker")).toBeTruthy());
    await waitFor(() => expect(screen.queryByText(/which programme/i)).toBeNull());
  });
});

/* The dialog stays mounted on the Dashboard and the Sources page: closing it
 * only flips `open`. Whatever it remembered from the last opening is what the
 * next save sends. */
describe("reopening the same mounted dialog", () => {
  beforeEach(() => {
    listSources.mockReset();
    createDestination.mockReset();
    createDestination.mockResolvedValue({ destination: { id: 1 }, warnings: [] });
  });
  afterEach(cleanup);

  type Props = { open: boolean; destination?: unknown; initialSourceId?: string };
  const dialog = (p: Props) => (
    <DestinationDialog
      open={p.open}
      onOpenChange={() => {}}
      destination={(p.destination ?? null) as never}
      initialSourceId={p.initialSourceId}
      onSaved={() => {}}
    />
  );
  const mount = (p: Props) => {
    const view = render(dialog(p), { wrapper: MemoryRouter });
    return (next: Props) => view.rerender(dialog(next));
  };
  const picker = () => screen.getByTestId("source-picker");
  const shows = (name: string) => waitFor(() => expect(picker().textContent).toContain(name));

  it("edit after edit shows the second destination's own programme", async () => {
    listSources.mockResolvedValue(two);
    const a = saved(1);
    const b = { ...saved(2), id: 10 };
    const set = mount({ open: true, destination: a });
    await shows("Main");
    set({ open: false, destination: a });
    set({ open: true, destination: b });
    await shows("Studio B");
  });

  it("add after add takes the card it was opened from", async () => {
    listSources.mockResolvedValue(two);
    const set = mount({ open: true, initialSourceId: "1" });
    await shows("Main");
    set({ open: false });
    set({ open: true, initialSourceId: "2" });
    await shows("Studio B");
  });

  it("does not seed a new destination from the previous opening's list", async () => {
    listSources.mockResolvedValueOnce([two[0]]);
    listSources.mockResolvedValue(two);
    const set = mount({ open: true });
    await waitFor(() => expect(listSources).toHaveBeenCalledTimes(1));
    set({ open: false });
    set({ open: true });
    await waitFor(() => expect(picker()).toBeTruthy());
    expect(picker().textContent).not.toContain("Main");
  });

  it("offers no stale list while the fresh one loads, and takes a pick after it", async () => {
    listSources.mockResolvedValueOnce(two);
    const set = mount({ open: true });
    await waitFor(() => expect(picker()).toBeTruthy());
    set({ open: false });
    let deliver: (v: unknown) => void = () => {};
    listSources.mockReturnValueOnce(new Promise((r) => (deliver = r)));
    set({ open: true });
    await waitFor(() => expect(screen.queryByTestId("source-picker")).toBeNull());
    deliver([...two]);
    await waitFor(() => expect(picker()).toBeTruthy());
    fireEvent.keyDown(picker(), { key: "Enter" });
    fireEvent.click(await screen.findByRole("option", { name: "Studio B" }));
    await shows("Studio B");
  });

  it("does not carry one destination's title, captions or tweet setting into a new one", async () => {
    listSources.mockResolvedValue([two[0]]);
    const x = { ...saved(1), platform: "x", goLiveTitle: "Sunday", captionMode: "burned", xGoLiveTweet: "never" };
    const set = mount({ open: true, destination: x });
    await waitFor(() => expect((document.getElementById("x-go-live-title") as HTMLInputElement).value).toBe("Sunday"));
    set({ open: false, destination: x });
    set({ open: true });
    fireEvent.click(await screen.findByRole("button", { name: en["addDest.choosePlatform"] }));
    fireEvent.click(screen.getByRole("button", { name: /^X( |$|\()/ }));
    const title = document.getElementById("x-go-live-title") as HTMLInputElement;
    expect(title.value).toBe("");
    fireEvent.change(document.getElementById("dest-key") ?? document.querySelector("input[type=password]")!, {
      target: { value: "k2" },
    });
    const url = document.getElementById("dest-url") as HTMLInputElement;
    if (!url.value) fireEvent.change(url, { target: { value: "rtmps://example.invalid/x" } });
    await waitFor(() => expect(listSources).toHaveBeenCalledTimes(2));
    for (let i = 0; i < 3; i++) fireEvent.click(screen.getByRole("button", { name: en["addDest.next"] }));
    fireEvent.click(screen.getByRole("button", { name: en["hooks.create"] }));
    await waitFor(() => expect(createDestination).toHaveBeenCalled());
    const body = createDestination.mock.calls[0][0];
    expect(body.goLiveTitle).toBe("");
    expect(body.captionMode ?? "off").toBe("off");
    expect(body.xGoLiveTweet).toBe("first");
  });
});
