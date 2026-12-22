import { PLATFORM_NAME, type KeyTone } from "./keyFace.js";
import { KEY_COLOURS, SHADE_SLOPE, SHADE_TOP, TITLE_COLOURS, type Rgb } from "../scripts/keyPalette.mjs";

// A DESTINATION KEY SAYS WHICH DESTINATION IT IS, IN WORDS. The state tile, the destination's name and,
// under it, its platform's name are drawn into the key image (setImage); the state and its reason stay
// the title (setTitle), drawn by Stream Deck at the bottom in the state's TitleColor, as on every key.
// So the words sit at the top and never take a title line.
//
// NO PLATFORM LOGO, AND NO ICON, IS DRAWN. Twitch generally does not approve its logo in third-party
// marketing, and the listing pictures must show what the plugin draws. test/keyImage.test.ts holds the
// image to a tile and text.
//
// The image is the whole face, not a layer: setImage replaces the state's PNG. So it draws the same
// tile scripts/icons.mjs draws (KEY_COLOURS, lit from the top by SHADE_TOP/SHADE_SLOPE, the same
// rounded corners), and the words in the state's TITLE colour, which test/keyContrast.test.ts already
// holds to WCAG AA on that tile and test/keyImage.test.ts checks again where the words sit.

/** The destination a key is about: the server's platform id and the operator's name for it. */
export interface DestinationMark {
  platform?: string;
  name?: string;
}

function round(n: number): number {
  return Math.round(n * 1000) / 1000;
}

/** Every unit below is in the face's own 144-unit square (the @2x key); the SVG scales to 72 px. */
export const FACE = 144;

/** The tile, as scripts/icons.mjs draws it: inset 0.02 of the key, corner radius 0.14. */
const TILE_INSET = 0.02 * FACE;
const TILE_RADIUS = 0.14 * FACE;

/** The room at the top and sides that the words keep clear of. */
export const BAND = { x: 11, y: 11, right: 11 } as const;
/** The name's largest and smallest sizes, either side of the title's own 22/144 (11 px on a 72 px key). */
export const NAME_MAX_PX = 34;
export const NAME_MIN_PX = 20;

/**
 * The sizes for a title of so many lines, which the words must clear: the name's largest, and the
 * platform line's (absent when there is no room for one). Five lines leave no room for either.
 */
function sizesFor(titleLines: number): { name: number; platform?: number } | undefined {
  if (titleLines <= 2) return { name: NAME_MAX_PX, platform: 20 };
  if (titleLines === 3) return { name: 26, platform: 18 };
  if (titleLines === 4) return { name: 22 };
  return undefined;
}

/** Baseline to cap top, and to the lowest descender, as fractions of the font size. */
const ASCENT = 0.76;
const DESCENT = 0.22;

/** What the face draws, as data: test/keyImage.test.ts reads this, destinationImage serialises it. */
export interface FaceLayout {
  tone: KeyTone;
  /** The tile's colour at its top and bottom edge (the gradient's stops). */
  tileTop: Rgb;
  tileBottom: Rgb;
  /** The words' colour: the state's title colour. */
  ink: Rgb;
  /** Absent when the title is too tall, or there is nothing to call the destination. */
  name?: TextLine;
  /** The platform's name, when the destination's own does not already say it. */
  platform?: TextLine;
}

/** One centred line of text: x is its middle. */
export interface TextLine {
  text: string;
  x: number;
  baseline: number;
  fontSize: number;
  width: number;
}

const shade = (c: Rgb, k: number): Rgb => c.map((v) => Math.min(255, Math.round(v * k))) as Rgb;

/**
 * The advance of one character as a fraction of the font size, for a bold sans: a deliberate
 * over-estimate, so a name that is drawn fits. Wide scripts (CJK, kana, hangul, full-width forms)
 * count as a full em.
 */
export function advance(ch: string): number {
  const cp = ch.codePointAt(0) ?? 0;
  if (
    (cp >= 0x1100 && cp <= 0x115f) ||
    (cp >= 0x2e80 && cp <= 0xa4cf) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe30 && cp <= 0xfe4f) ||
    (cp >= 0xff00 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    cp >= 0x1f000
  ) {
    return 1;
  }
  if (" ".includes(ch)) return 0.28;
  if ("iIljtf!.,:;'|()[]r1".includes(ch)) return 0.32;
  if (ch === "W") return 0.96; // the widest: at 0.9 a run of them touched the tile's edges
  if ("mwM@%".includes(ch)) return 0.9;
  if (ch >= "A" && ch <= "Z") return 0.72;
  return 0.58;
}

export const textWidth = (text: string, px: number): number => [...text].reduce((w, c) => w + advance(c), 0) * px;

/** The name as it fits the width: the largest size down to NAME_MIN_PX, then cut with an ellipsis. */
export function fitName(text: string, room: number, maxPx = NAME_MAX_PX): { text: string; fontSize: number; width: number } {
  for (let px = maxPx; px >= NAME_MIN_PX; px -= 1) {
    const w = textWidth(text, px);
    if (w <= room) return { text, fontSize: px, width: w };
  }
  const chars = [...text];
  while (chars.length > 1 && textWidth(`${chars.join("")}…`, NAME_MIN_PX) > room) chars.pop();
  const cut = `${chars.join("").trimEnd()}…`;
  return { text: cut, fontSize: NAME_MIN_PX, width: textWidth(cut, NAME_MIN_PX) };
}

/** A code point XML 1.0 can carry: anything else would make the SVG malformed, escaped or not. */
function xmlChar(cp: number): boolean {
  return (
    cp === 0x9 || cp === 0xa || cp === 0xd || (cp >= 0x20 && cp <= 0xd7ff) || (cp >= 0xe000 && cp <= 0xfffd) || (cp >= 0x10000 && cp <= 0x10ffff)
  );
}

/** The platform's name as it writes it, for the platforms the plugin knows. */
const knownPlatform = (platform = ""): string | undefined => (Object.hasOwn(PLATFORM_NAME, platform) ? PLATFORM_NAME[platform] : undefined);

/** The name a key shows: the destination's own, else the platform's, without control characters or
 *  anything XML cannot carry (U+FFFE, a lone surrogate), each of which becomes a space. */
export function displayName(mark: DestinationMark): string {
  const clean = [...(mark.name ?? "")].map((ch) => {
    const cp = ch.codePointAt(0) ?? 0;
    return xmlChar(cp) && cp !== 0x7f && cp >= 0x20 ? ch : " ";
  });
  const own = clean.join("").replace(/\s+/g, " ").trim();
  return own || knownPlatform(mark.platform) || (mark.platform ?? "");
}

/**
 * The second line: the platform's name, unless the plugin does not know the platform or the name shown
 * already says it, ignoring case. The website's 3D deck uses this same function.
 */
export function platformLine(mark: DestinationMark, name: string): string | undefined {
  const word = knownPlatform(mark.platform);
  if (!word) return undefined;
  // "X" is one letter, so only the word itself counts: "Max" does not say which platform it is.
  const own = name.toLowerCase();
  const says = word.length === 1 ? own.split(/[^\p{L}\p{N}]+/u).includes(word.toLowerCase()) : own.includes(word.toLowerCase());
  return says ? undefined : word;
}

/** The layout of a destination key's image for a state, its destination and its title's line count. */
export function destinationLayout(tone: KeyTone, mark: DestinationMark, titleLines: number): FaceLayout {
  const base = KEY_COLOURS[tone] as Rgb;
  const layout: FaceLayout = {
    tone,
    tileTop: shade(base, SHADE_TOP),
    tileBottom: shade(base, SHADE_TOP - SHADE_SLOPE),
    ink: TITLE_COLOURS[tone] as Rgb,
  };
  const sizes = sizesFor(titleLines);
  const text = displayName(mark);
  if (!sizes || !text) return layout;
  const x = FACE / 2;
  const fit = fitName(text, FACE - BAND.x - BAND.right, sizes.name);
  const baseline = BAND.y + fit.fontSize * ASCENT;
  layout.name = { ...fit, x, baseline: round(baseline) };
  const word = platformLine(mark, text);
  if (word && sizes.platform) {
    // Always smaller than the name, including a long name shrunk to its minimum.
    const fontSize = Math.min(sizes.platform, fit.fontSize - 4);
    layout.platform = {
      text: word,
      x,
      fontSize,
      width: textWidth(word, fontSize),
      baseline: round(baseline + fit.fontSize * DESCENT + fontSize * ASCENT),
    };
  }
  return layout;
}

const rgb = (c: Rgb) => `rgb(${c[0]},${c[1]},${c[2]})`;
const xml = (s: string) =>
  s.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;").replaceAll('"', "&quot;").replaceAll("'", "&apos;");

/** The layout as an SVG document. */
export function layoutSvg(l: FaceLayout): string {
  const ink = rgb(l.ink);
  const text = (line: TextLine | undefined) =>
    line
      ? `<text x="${line.x}" y="${line.baseline}" text-anchor="middle" font-family="Helvetica Neue, Helvetica, Arial, sans-serif" font-weight="700" font-size="${line.fontSize}" fill="${ink}">${xml(line.text)}</text>`
      : "";
  return (
    `<svg xmlns="http://www.w3.org/2000/svg" width="${FACE}" height="${FACE}" viewBox="0 0 ${FACE} ${FACE}">` +
    `<defs><linearGradient id="tile" x1="0" y1="0" x2="0" y2="${FACE}" gradientUnits="userSpaceOnUse">` +
    `<stop offset="0" stop-color="${rgb(l.tileTop)}"/><stop offset="1" stop-color="${rgb(l.tileBottom)}"/></linearGradient></defs>` +
    `<rect x="${round(TILE_INSET)}" y="${round(TILE_INSET)}" width="${round(FACE - 2 * TILE_INSET)}" height="${round(FACE - 2 * TILE_INSET)}" rx="${round(TILE_RADIUS)}" fill="url(#tile)"/>` +
    text(l.name) +
    text(l.platform) +
    `</svg>`
  );
}

/**
 * Sends a key's image only when it, or the key's state, has changed since the last image that was
 * accepted. Keyed on the pair, because Stream Deck applies an image to a state: after a state change
 * the image is sent again, whichever states the app applied the last one to. A send that fails is
 * forgotten, so the next paint sends again; a stale name can never be left over a padlock or a plain
 * face because one clear did not get through.
 */
export function imagePainter(send: (image: string | undefined) => Promise<void>) {
  let state: number | undefined;
  let painted: string | undefined;
  return {
    state(next: number): void {
      state = next;
    },
    async paint(image: string | undefined): Promise<void> {
      const key = `${state}|${image ?? ""}`;
      if (key === painted) return;
      painted = undefined;
      await send(image);
      painted = key;
    },
  };
}

/**
 * The key image for setImage: the SVG as a base64 data URL with its MIME type, a form Stream Deck
 * documents for setImage. Base64 rather than raw text, so the gradient's "#tile" reference can never
 * be read as a URL fragment.
 */
export function destinationImage(tone: KeyTone, mark: DestinationMark, titleLines: number): string {
  const svg = layoutSvg(destinationLayout(tone, mark, titleLines));
  return `data:image/svg+xml;base64,${Buffer.from(svg, "utf8").toString("base64")}`;
}
