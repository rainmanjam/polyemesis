// A destination key's image: the state tile, the destination's name and, under it, its platform's name,
// drawn by src/keyImage.ts and sent with setImage. NO platform logo and no icon: names are text. The state
// and its reason stay the title, so these tests hold the image to three things: it is the same tile the
// manifest's PNG is, its words read on that tile (WCAG AA, as test/keyContrast.test.ts holds the title),
// and it never reaches a title's lines.
import { describe, expect, it } from "vitest";
import { destinationFace } from "../src/keyFace.js";
import {
  BAND,
  FACE,
  NAME_MAX_PX,
  NAME_MIN_PX,
  destinationImage,
  destinationLayout,
  displayName,
  fitName,
  imagePainter,
  layoutSvg,
  platformLine,
  textWidth,
  type DestinationMark,
} from "../src/keyImage.js";
import type { DestStatus } from "../src/model.js";
import { KEY_STATE } from "../src/render.js";
import { ADMIN, PAIRED, READ, json, runtimeFor, settle, surface } from "./fakeInstall.js";
import { contrast, KEY_COLOURS, SHADE_SLOPE, SHADE_TOP, TITLE_COLOURS } from "../scripts/keyPalette.mjs";

const AA = 4.5;
const TONES = Object.keys(KEY_STATE) as (keyof typeof KEY_STATE)[];
const KNOWN = { youtube: "YouTube", twitch: "Twitch", facebook: "Facebook", kick: "Kick", x: "X" } as const;

/** What facekit and the device draw for a title: 22/144 type, 1.14 line height, 9/144 off the bottom. */
const TITLE_LINE = 22 * 1.14;
const TITLE_BOTTOM = 9;
const titleTop = (lines: number) => FACE - TITLE_BOTTOM - lines * TITLE_LINE;

const decode = (url: string) => {
  const m = /^data:image\/svg\+xml;base64,(.+)$/.exec(url);
  if (!m) throw new Error(`not an SVG data URL: ${url.slice(0, 40)}`);
  return Buffer.from(m[1]!, "base64").toString("utf8");
};

const LINES = [1, 2, 3, 4, 5];
/** Baseline to the lowest descender, as a fraction of the size. */
const DESCENT = 0.22;

describe("the tile is the manifest's tile", () => {
  it.each(TONES)("%s: the state colour, lit from the top as scripts/icons.mjs lights it", (tone) => {
    const l = destinationLayout(tone, { platform: "twitch", name: "Club TV" }, 1);
    const base = KEY_COLOURS[tone]!;
    expect(l.tileTop).toEqual(base.map((c) => Math.min(255, Math.round(c * SHADE_TOP))));
    expect(l.tileBottom).toEqual(base.map((c) => Math.min(255, Math.round(c * (SHADE_TOP - SHADE_SLOPE)))));
    expect(l.ink).toEqual(TITLE_COLOURS[tone]);
  });
});

describe("the words read on the tile", () => {
  it.each(TONES)("%s: the ink reaches AA from the name to the bottom of the platform line", (tone) => {
    const base = KEY_COLOURS[tone]!;
    const ink = TITLE_COLOURS[tone]!;
    const l = destinationLayout(tone, { platform: "youtube", name: "Club TV" }, 1);
    const bottom = l.platform!.baseline + l.platform!.fontSize * DESCENT;
    for (const y of [BAND.y, bottom]) {
      const k = SHADE_TOP - SHADE_SLOPE * (y / FACE);
      const tile = base.map((c) => Math.min(255, Math.round(c * k)));
      expect(contrast(ink, tile), `${tone} at y=${y}`).toBeGreaterThanOrEqual(AA);
    }
    const svg = layoutSvg(l);
    expect(svg.match(new RegExp(`<text [^>]*fill="rgb\\(${ink.join(",")}\\)"`, "g"))).toHaveLength(2);
    expect(svg).not.toContain("opacity");
  });
});

// The plugin must never draw a platform's logo (nor the neutral icon that stood in for one): Twitch
// generally does not approve its logo in third-party marketing, and the listing pictures show what the
// plugin draws. An image that is only a tile and text has nowhere to put one.
describe("no logo and no icon, ever", () => {
  const platforms = [...Object.keys(KNOWN), "custom", "rumble", "constructor", "", undefined];

  it.each(TONES)("%s: the image holds only the tile and text, for every platform", (tone) => {
    for (const platform of platforms) {
      for (const lines of LINES) {
        const svg = decode(destinationImage(tone, { platform, name: "Club TV" }, lines));
        const elements = [...new Set([...svg.matchAll(/<([A-Za-z][\w-]*)/g)].map((m) => m[1]!))];
        const allowed = ["svg", "defs", "linearGradient", "stop", "rect", "text"];
        expect(elements.filter((e) => !allowed.includes(e)), `${platform} ${lines}`).toEqual([]);
        expect(svg.match(/<rect /g)).toHaveLength(1);
      }
    }
  });
});

describe("the platform's name under the destination's", () => {
  it.each(Object.entries(KNOWN).filter(([p]) => p !== "x"))("%s: written out when the name does not say it", (platform, word) => {
    const l = destinationLayout("live", { platform, name: "Club TV" }, 1);
    expect(l.name?.text).toBe("Club TV");
    expect(l.platform?.text).toBe(word);
    expect(l.platform!.fontSize).toBeLessThan(l.name!.fontSize);
    expect(layoutSvg(l)).toContain(`>${word}</text>`);
  });

  it("is written for X too", () => {
    expect(platformLine({ platform: "x", name: "Club TV" }, "Club TV")).toBe("X");
  });

  it.each(["Max", "Xbox night"])("a destination on X named %j still says X on its second line", (name) => {
    expect(destinationLayout("live", { name, platform: "x" }, 1).platform?.text).toBe("X");
  });

  it.each([
    ["youtube", "YouTube"],
    ["youtube", "my YOUTUBE channel"],
    ["twitch", "twitch"],
    ["facebook", "Facebook page"],
    ["kick", "KickOff"],
    ["x", "X clips"],
    ["x", "club on x"],
  ])("%s named %j already says it, so there is no second line", (platform, name) => {
    expect(destinationLayout("live", { platform, name }, 1).platform).toBeUndefined();
  });

  it.each(["custom", "rumble", "trovo", "", "constructor", "__proto__", undefined])("none for a platform the plugin does not know: %j", (platform) => {
    const l = destinationLayout("live", { platform, name: "Club TV" }, 1);
    expect(l.name?.text).toBe("Club TV");
    expect(l.platform).toBeUndefined();
  });

  it("survives a destination with no platform and no name", () => {
    const bare = {} as DestinationMark;
    expect(displayName(bare)).toBe("");
    expect(decode(destinationImage("live", bare, 1))).not.toContain("<text");
  });
});

describe("the name", () => {
  it("is centred, and takes the whole width the icon used to share", () => {
    const l = destinationLayout("live", { platform: "kick", name: "Kick" }, 1);
    expect(l.name).toMatchObject({ fontSize: NAME_MAX_PX, x: FACE / 2 });
    expect(layoutSvg(l)).toContain('text-anchor="middle"');
  });

  it("falls back to the platform's name, then the server's word, when the destination has none", () => {
    expect(displayName({ platform: "x", name: "" })).toBe("X");
    expect(displayName({ platform: "youtube", name: "  " })).toBe("YouTube");
    expect(displayName({ platform: "rumble", name: "" })).toBe("rumble");
    expect(displayName({ platform: "constructor", name: "" })).toBe("constructor");
    // and that fallback is not then repeated on the second line
    expect(destinationLayout("live", { platform: "x", name: "" }, 1)).toMatchObject({ name: { text: "X" } });
    expect(destinationLayout("live", { platform: "x", name: "" }, 1).platform).toBeUndefined();
  });

  it("drops control characters and runs of space", () => {
    expect(displayName({ platform: "kick", name: "a\n\tb\u0000  c" })).toBe("a b c");
    expect(displayName({ platform: "kick", name: "a\u0007b\u007fc" })).toBe("a b c");
  });

  it("drops what XML cannot carry, so a server's name can never make the SVG malformed", () => {
    expect(displayName({ platform: "kick", name: "a\ufffeb\uffffc\ud800d" })).toBe("a b c d");
    expect(displayName({ platform: "kick", name: "😀 Kick" })).toBe("😀 Kick");
  });

  it("is escaped, so a name can never inject markup into the image", () => {
    const svg = decode(destinationImage("live", { platform: "custom", name: `<b>"&'` }, 1));
    expect(svg).toContain(">&lt;b&gt;&quot;&amp;&apos;</text>");
    expect(svg).not.toContain("<b>");
  });

  const NAMES = ["X", "Kick", "Club TV", "Studio RTMP", "YouTube main channel", "A very long destination name indeed", "ライブ配信チャンネル", "WWWWWWWWWWWW"];

  it.each(NAMES)("%j and its second line stay inside the key and above a title of any height", (name) => {
    for (const lines of [1, 2, 3, 4]) {
      const l = destinationLayout("live", { platform: "facebook", name }, lines);
      const n = l.name!;
      for (const t of [n, ...(l.platform ? [l.platform] : [])]) {
        expect(t.x - t.width / 2).toBeGreaterThanOrEqual(BAND.x);
        expect(t.x + t.width / 2).toBeLessThanOrEqual(FACE - BAND.right);
        expect(t.width).toBeCloseTo(textWidth(t.text, t.fontSize));
        expect(t.baseline + t.fontSize * DESCENT, `${lines} lines`).toBeLessThanOrEqual(titleTop(lines));
      }
      expect(n.fontSize).toBeGreaterThanOrEqual(NAME_MIN_PX);
      if (l.platform) expect(l.platform.fontSize).toBeLessThan(n.fontSize);
      if (l.platform) expect(l.platform.baseline - l.platform.fontSize * 0.72).toBeGreaterThan(n.baseline);
      if (n.text !== name) {
        expect(n.text.endsWith("…")).toBe(true);
        expect(n.fontSize).toBe(NAME_MIN_PX);
      }
    }
  });

  it("is shrunk before it is cut", () => {
    const fit = fitName("Facebook", 122);
    expect(fit.text).toBe("Facebook");
    expect(fit.fontSize).toBeLessThan(NAME_MAX_PX);
    expect(fit.fontSize).toBeGreaterThanOrEqual(NAME_MIN_PX);
  });

  it("counts wide scripts as a full em, so a CJK name is cut where a Latin one of the same length is not", () => {
    expect(textWidth("配信", 10)).toBe(20);
    expect(fitName("ライブ配信チャンネル", 110).text.endsWith("…")).toBe(true);
    expect(fitName("Live chann", 110).text).toBe("Live chann");
  });

  it("outlasts the platform line on a tall title: four lines leave the name, five leave the tile", () => {
    const mark = { platform: "twitch", name: "Club TV" };
    expect(destinationLayout("error", mark, 3).platform?.text).toBe("Twitch");
    const four = destinationLayout("error", mark, 4);
    expect(four.name?.text).toBe("Club TV");
    expect(four.platform).toBeUndefined();
    expect(decode(destinationImage("error", mark, 5))).not.toContain("<text");
  });
});

describe("the image", () => {
  it("is a base64 SVG data URL of the layout, 144 units square", () => {
    const svg = decode(destinationImage("warn", { platform: "twitch", name: "Twitch" }, 1));
    expect(svg).toBe(layoutSvg(destinationLayout("warn", { platform: "twitch", name: "Twitch" }, 1)));
    expect(svg).toMatch(/^<svg xmlns="http:\/\/www.w3.org\/2000\/svg" width="144" height="144" viewBox="0 0 144 144">/);
    expect(svg).toContain('fill="url(#tile)"');
    // The ink on warn is the near-black title colour, not white.
    const [r, g, b] = TITLE_COLOURS.warn!;
    expect(svg).toContain(`fill="rgb(${r},${g},${b})"`);
  });
});

describe("destinationFace carries the destination it is about", () => {
  const dest = (over: Partial<DestStatus> = {}): DestStatus => ({
    id: 2,
    name: "Twitch",
    platform: "twitch",
    enabled: true,
    sourceId: 7,
    process: { state: "failed" },
    reason: { cause: "timeout" },
    ...over,
  });

  it("on every face of a bound destination", () => {
    expect(destinationFace(dest(), 7, null).mark).toEqual({ platform: "twitch", name: "Twitch" });
    expect(destinationFace(dest({ process: { state: "running" }, reason: null }), undefined, null).mark).toEqual({
      platform: "twitch",
      name: "Twitch",
    });
  });

  it("never on a missing destination or one on another programme", () => {
    expect(destinationFace(undefined, 7, null).mark).toBeUndefined();
    expect(destinationFace(dest({ sourceId: 8 }), 7, null).mark).toBeUndefined();
  });
});

describe("the runtime paints the image on destination keys only", () => {
  const status = (over: Record<string, unknown> = {}) =>
    json(200, {
      destinations: [{ id: 2, name: "Twitch", platform: "twitch", enabled: true, sourceId: 7, process: { state: "running" }, ...over }],
      source: { id: 7 },
    });

  async function paint(routes: Record<string, ReturnType<typeof json>>, kind: "destination" | "goLive", settings = {}) {
    const { rt } = runtimeFor(routes);
    rt.configure(PAIRED);
    await rt.verify();
    const s = surface("k", kind, settings);
    rt.add(s);
    await rt.tick();
    await settle();
    return { rt, s };
  }

  it("draws the destination's name in the state's tile, beside the state title", async () => {
    const { s } = await paint({ "GET /api/v1/auth/connection": ADMIN, "GET /api/v1/status": status() }, "destination", {
      sourceId: 7,
      destinationId: 2,
    });
    expect(s.states.at(-1)).toBe(KEY_STATE.live);
    expect(s.titles.at(-1)).toBe("Live");
    expect(s.images.at(-1)).toBe(destinationImage("live", { platform: "twitch", name: "Twitch" }, 1));
  });

  it("counts the title's lines, so a tall title drops the platform line", async () => {
    const { s } = await paint(
      {
        "GET /api/v1/auth/connection": ADMIN,
        "GET /api/v1/status": status({ name: "Club TV", process: { state: "failed" }, reason: { cause: "timeout" }, backupError: "down", delaySeconds: 30 }),
      },
      "destination",
      { sourceId: 7, destinationId: 2 },
    );
    const lines = s.titles.at(-1)!.split("\n").length;
    expect(lines).toBeGreaterThan(3);
    const image = s.images.at(-1)!;
    expect(image).toBe(destinationImage("error", { platform: "twitch", name: "Club TV" }, lines));
    expect(decode(image)).not.toContain(">Twitch<");
  });

  it("still draws the name when the server's record has no platform field", async () => {
    const { s } = await paint(
      { "GET /api/v1/auth/connection": ADMIN, "GET /api/v1/status": status({ name: "Club TV", platform: undefined }) },
      "destination",
      { sourceId: 7, destinationId: 2 },
    );
    expect(s.titles.at(-1)).toBe("Live");
    const svg = decode(s.images.at(-1)!);
    expect(svg).toContain(">Club TV</text>");
    expect(svg.match(/<text /g)).toHaveLength(1);
  });

  it("goes back to the manifest's image when the key is not about a destination it can vouch for", async () => {
    const missing = await paint({ "GET /api/v1/auth/connection": ADMIN, "GET /api/v1/status": status() }, "destination", {
      sourceId: 7,
      destinationId: 9,
    });
    expect(missing.s.images.at(-1)).toBeUndefined();
    expect(missing.s.images.length).toBeGreaterThan(0);

    const down = await paint({ "GET /api/v1/auth/connection": ADMIN }, "destination", { sourceId: 7, destinationId: 2 });
    expect(down.s.images.length).toBeGreaterThan(0);
    expect(down.s.images.every((i) => i === undefined)).toBe(true);
  });

  it("puts the padlock back on a read token's tap", async () => {
    const { rt, s } = await paint({ "GET /api/v1/auth/connection": READ, "GET /api/v1/status": status() }, "destination", {
      sourceId: 7,
      destinationId: 2,
    });
    expect(s.images.at(-1)).toMatch(/^data:image\/svg/);
    await rt.pressDestination("k");
    expect(s.states.at(-1)).toBe(KEY_STATE.needsAdmin);
    expect(s.images.at(-1)).toBeUndefined();
  });

  it("never sends an image to another kind of key", async () => {
    const { s } = await paint({ "GET /api/v1/auth/connection": ADMIN, "GET /api/v1/status": status() }, "goLive", { sourceId: 7 });
    expect(s.titles.length).toBeGreaterThan(0);
    expect(s.images).toEqual([]);
  });
});

describe("imagePainter: the plugin adapter's dedupe", () => {
  function painter(fail = () => false) {
    const sent: (string | undefined)[] = [];
    const p = imagePainter(async (image) => {
      if (fail()) throw new Error("socket closed");
      sent.push(image);
    });
    return { p, sent };
  }

  it("sends an image once while neither it nor the state changes", async () => {
    const { p, sent } = painter();
    p.state(1);
    await p.paint("a");
    await p.paint("a");
    expect(sent).toEqual(["a"]);
  });

  it("sends again after a state change, and for a new image", async () => {
    const { p, sent } = painter();
    p.state(1);
    await p.paint("a");
    p.state(3);
    await p.paint("a");
    await p.paint("b");
    await p.paint(undefined);
    await p.paint(undefined);
    expect(sent).toEqual(["a", "a", "b", undefined]);
  });

  it("forgets a send that failed, so a clear that did not get through is sent again", async () => {
    let down = false;
    const { p, sent } = painter(() => down);
    p.state(1);
    await p.paint("logo");
    down = true;
    await expect(p.paint(undefined)).rejects.toThrow("socket closed");
    down = false;
    await p.paint(undefined);
    expect(sent).toEqual(["logo", undefined]);
    // and a failed send of the SAME image as before is not taken for that earlier success either
    down = true;
    await expect(p.paint("logo")).rejects.toThrow();
    down = false;
    await p.paint(undefined);
    expect(sent).toEqual(["logo", undefined, undefined]);
  });
});
