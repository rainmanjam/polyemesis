// @vitest-environment jsdom

import { cleanup, render } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { FacebookGlyph, KickGlyph, TwitchGlyph, XGlyph, YouTubeGlyph } from "./platformGlyphs";

/* The platforms' marks carry the platforms' colours, and no caller can repaint
 * them. Tinting them with the theme's accents gave a blue Twitch Glitch, a cyan
 * Facebook "f" and a theme-red YouTube icon -- each a recolour its owner's
 * guidelines forbid. The callers still pass `text-*` classes (the same prop
 * tints the lucide stand-ins for Rumble and unknown platforms), so the test is
 * that such a class, or even an explicit fill, changes nothing. */

afterEach(() => cleanup());

const MARKS = {
  YouTube: { Glyph: YouTubeGlyph, fills: ["#FF0033", "#FFFFFF"] },
  Facebook: { Glyph: FacebookGlyph, fills: ["#FFFFFF", "#0866FF"] },
  Twitch: { Glyph: TwitchGlyph, fills: ["var(--brand-mono)"] },
  Kick: { Glyph: KickGlyph, fills: ["var(--brand-mono)"] },
  X: { Glyph: XGlyph, fills: ["var(--brand-mono)"] },
} as const;

function fillsOf(el: Element) {
  return [...el.querySelectorAll("path")].map((p) => p.getAttribute("fill"));
}

describe("a platform's mark", () => {
  for (const [name, { Glyph, fills }] of Object.entries(MARKS)) {
    it(`${name} is drawn in its own colours`, () => {
      const { container } = render(<Glyph />);
      expect(fillsOf(container)).toEqual(fills);
    });

    it(`${name} cannot be tinted by a caller`, () => {
      const { container } = render(<Glyph className="text-down" fill="currentColor" />);
      const svg = container.querySelector("svg")!;
      expect(svg.getAttribute("fill")).toBe("none");
      expect(fillsOf(container)).toEqual(fills);
      expect(fillsOf(container)).not.toContain("currentColor");
    });
  }
});
