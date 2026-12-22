// @vitest-environment jsdom

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { translate } from "@/lib/i18n";

/* The Library offers a clip/watch link per recording when the server has the
 * job queue that cuts clips (LibraryView.jobsAvailable). The Recordings page
 * lists the same files and offers the same link under the same rule. */

let jobsAvailable = true;

const RECORDING = {
  id: 7,
  filename: "rec-0007.mkv",
  startedAt: "2026-11-04T12:00:00Z",
  durationMs: 60_000,
  bytes: 1000,
  tracks: 2,
};

vi.mock("@/lib/api", () => ({
  http: { get: () => Promise.resolve([]) },
  api: {
    listRecordings: () => Promise.resolve([RECORDING]),
    recordingUsage: () => Promise.resolve({ bytes: 0, files: 0, storage: { halted: false, reason: null } }),
    getSettings: () => Promise.resolve({ recording: { enabled: false }, postProd: {} }),
    library: () => Promise.resolve({ jobsAvailable }),
    downloadUrl: (id: number) => `/dl/${id}`,
  },
}));
vi.mock("@/hooks/useLiveData", () => ({
  useLiveData: () => ({ recordingsRevision: 0, status: null }),
  useIngestLive: () => false,
}));
vi.mock("@/components/RecordingChatMenu", () => ({ RecordingChatMenu: () => null }));
vi.mock("@/components/StorageTargetsCard", () => ({ StorageTargetsCard: () => null }));

const { RecordingsPage } = await import("./RecordingsPage");

afterEach(cleanup);

const draw = () =>
  render(
    <MemoryRouter>
      <RecordingsPage />
    </MemoryRouter>,
  );

const clip = () => screen.queryByRole("link", { name: translate("en", "lib.clip") });

describe("RecordingsPage: the Library's clip/watch link", () => {
  it("links each recording to its clip editor", async () => {
    jobsAvailable = true;
    draw();
    await screen.findByText(RECORDING.filename);
    await vi.waitFor(() => expect(clip()?.getAttribute("href")).toBe("/clips/7"));
  });

  it("offers no link where the server cannot cut clips", async () => {
    jobsAvailable = false;
    draw();
    await screen.findByText(RECORDING.filename);
    await Promise.resolve();
    expect(clip()).toBeNull();
  });
});
