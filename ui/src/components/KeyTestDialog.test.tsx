// @vitest-environment jsdom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";

import { DestinationCard } from "./DestinationCard";
import { api } from "@/lib/api";
import type { DestStatus } from "@/lib/types";

/* "Test this key" is Twitch's alone (no other platform here has a private
 * test), and nothing is sent until the operator has read what will happen. */
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function open(platform: string, extra: Partial<DestStatus> = {}) {
  const noop = () => {};
  const dest = {
    id: 7,
    name: "Channel",
    kind: "rtmp",
    platform,
    enabled: false,
    summary: "",
    tracks: null,
    filterComplex: "",
    normalization: "off",
    warnings: null,
    ...extra,
  } as DestStatus;
  render(
    <MemoryRouter>
      <DestinationCard
        dest={dest}
        onStart={noop}
        onStop={noop}
        onRestart={noop}
        onEdit={noop}
        onDelete={noop}
        onRefreshKey={noop}
        onMoveEarlier={noop}
        onMoveLater={noop}
        canMoveEarlier={false}
        canMoveLater={false}
      />
    </MemoryRouter>,
  );
  fireEvent.keyDown(screen.getByRole("button", { name: /Actions for Channel/ }), { key: "ArrowDown" });
}

describe("the Test this key action", () => {
  it.each(["youtube", "kick", "facebook", "x", "custom"])("is not offered on %s", (platform) => {
    open(platform);
    expect(screen.queryByText("Test this key")).toBeNull();
  });

  it("is not offered while the destination is switched on", () => {
    open("twitch", { enabled: true });
    expect(screen.queryByText("Test this key")).toBeNull();
  });

  it.each([
    ["accepted", /^Accepted\./],
    ["rejected", /^Rejected\./],
    ["could_not_connect", /^Could not connect\./],
  ] as const)("explains first, then reports %s", async (result, sentence) => {
    const test = vi.spyOn(api, "testStreamKey").mockResolvedValue({ result });
    open("twitch");
    fireEvent.click(screen.getByText("Test this key"));
    expect(screen.getByText(/does not go live/)).toBeTruthy();
    expect(screen.getByText(/cannot show which channel/)).toBeTruthy();
    expect(test).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Start test" }));
    expect(await screen.findByText(sentence)).toBeTruthy();
    expect(test).toHaveBeenCalledWith(7);
  });

  it("shows the server's refusal", async () => {
    vi.spyOn(api, "testStreamKey").mockRejectedValue(new Error("this stream key is in use"));
    open("twitch");
    fireEvent.click(screen.getByText("Test this key"));
    fireEvent.click(screen.getByRole("button", { name: "Start test" }));
    expect(await screen.findByText("this stream key is in use")).toBeTruthy();
  });
});
