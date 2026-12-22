// @vitest-environment jsdom

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it } from "vitest";

import { ChatTimeline } from "./ChatPanel";
import type { ChatMessage } from "@/lib/types";

/* YouTube's API branding rules: any YouTube logo in an application "must link
 * back to YouTube content". The icon on a YouTube message links to the
 * author's channel -- the author id the server sends for YouTube is the
 * channel id, and lib/platformLinks.ts already builds that URL for the
 * message menu. Other platforms' icons stay plain marks. */

beforeAll(() => {
  if (!Element.prototype.scrollTo) Element.prototype.scrollTo = () => {};
});
afterEach(() => cleanup());

const CHANNEL = "UCabcdefghijklmnopqrstuv";

const msg = (platform: ChatMessage["platform"], id?: string): ChatMessage =>
  ({ id: `m-${platform}`, platform, author: { id, name: "viewer" }, text: "hi", at: "" }) as ChatMessage;

describe("the icon on a chat message", () => {
  it("links to the author's channel on a YouTube message", () => {
    render(<ChatTimeline messages={[msg("youtube", CHANNEL)]} />);
    const link = screen.getByRole("link", { name: /viewer.*YouTube/ });
    expect(link.getAttribute("href")).toBe(`https://www.youtube.com/channel/${CHANNEL}`);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toContain("noopener");
  });

  it("is not a link when a YouTube message has no author id", () => {
    render(<ChatTimeline messages={[msg("youtube", "")]} />);
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("is not a link on other platforms", () => {
    render(<ChatTimeline messages={[msg("twitch", CHANNEL)]} />);
    expect(screen.queryByRole("link")).toBeNull();
  });
});
