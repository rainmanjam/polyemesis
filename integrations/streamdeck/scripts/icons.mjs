// Draws the plugin's icons: key faces, action list icons, the category icon and
// the plugin icon. No image library and no network: each glyph is a set of
// shapes (circles, rounded rectangles, capsules, triangles, arcs) tested per
// sub-pixel, so the edges are anti-aliased and crisp at every size the manifest
// asks for. The output is committed, so the build never needs this script.
//
// Run: node scripts/icons.mjs
import { writeFileSync, mkdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { deflateSync } from "node:zlib";
import { KEY_COLOURS, SHADE_SLOPE, SHADE_TOP, TITLE_COLOURS } from "./keyPalette.mjs";

const ROOT = join(dirname(fileURLToPath(import.meta.url)), "..", "com.polyemesis.streamdeck.sdPlugin", "imgs");

// ---- colour -------------------------------------------------------------
//
// The key face palette, the title colour and the tile's lighting live in
// keyPalette.mjs, so test/keyContrast.test.ts checks the very values drawn here.
const INK = [255, 255, 255];

// ---- shapes, in unit coordinates (0..1 across the icon) -------------------

const inRoundRect = (x0, y0, x1, y1, r) => (x, y) => {
  if (x < x0 || x > x1 || y < y0 || y > y1) return false;
  const cx = Math.min(Math.max(x, x0 + r), x1 - r);
  const cy = Math.min(Math.max(y, y0 + r), y1 - r);
  return (x - cx) ** 2 + (y - cy) ** 2 <= r * r;
};
const inCircle = (cx, cy, r) => (x, y) => (x - cx) ** 2 + (y - cy) ** 2 <= r * r;
const inRing = (cx, cy, r, w) => (x, y) => {
  const d2 = (x - cx) ** 2 + (y - cy) ** 2;
  return d2 <= (r + w / 2) ** 2 && d2 >= (r - w / 2) ** 2;
};
/** A ring segment between two angles in degrees, measured clockwise from the top. */
const inArc = (cx, cy, r, w, fromDeg, toDeg) => (x, y) => {
  if (!inRing(cx, cy, r, w)(x, y)) return false;
  let a = (Math.atan2(x - cx, cy - y) * 180) / Math.PI;
  if (a < 0) a += 360;
  return a >= fromDeg && a <= toDeg;
};
/** A straight bar with round ends. */
const inCapsule = (x0, y0, x1, y1, w) => (x, y) => {
  const dx = x1 - x0;
  const dy = y1 - y0;
  const t = Math.min(1, Math.max(0, ((x - x0) * dx + (y - y0) * dy) / (dx * dx + dy * dy)));
  return (x - (x0 + t * dx)) ** 2 + (y - (y0 + t * dy)) ** 2 <= (w / 2) ** 2;
};
const inTriangle = (pts) => (x, y) => {
  const sign = (p, q, r) => (p[0] - r[0]) * (q[1] - r[1]) - (q[0] - r[0]) * (p[1] - r[1]);
  const p = [x, y];
  const d1 = sign(p, pts[0], pts[1]);
  const d2 = sign(p, pts[1], pts[2]);
  const d3 = sign(p, pts[2], pts[0]);
  const neg = d1 < 0 || d2 < 0 || d3 < 0;
  const pos = d1 > 0 || d2 > 0 || d3 > 0;
  return !(neg && pos);
};
const any = (...fns) => (x, y) => fns.some((f) => f(x, y));
/** Inside a, outside b: cut-outs, so a glyph reads at 20 px as one silhouette. */
const minus = (a, b) => (x, y) => a(x, y) && !b(x, y);

// ---- rasteriser ----------------------------------------------------------

const SAMPLES = 4;

/**
 * Sums the covered sub-pixels of one pixel. Returns [r, g, b, a]: the colour sums and how many
 * sub-pixels were covered (a is the count, not an alpha).
 */
function samplePixel(paint, size, px, py) {
  let r = 0;
  let g = 0;
  let b = 0;
  let a = 0;
  for (let sy = 0; sy < SAMPLES; sy++) {
    for (let sx = 0; sx < SAMPLES; sx++) {
      const x = (px + (sx + 0.5) / SAMPLES) / size;
      const y = (py + (sy + 0.5) / SAMPLES) / size;
      const c = paint(x, y);
      if (!c) continue;
      r += c[0];
      g += c[1];
      b += c[2];
      a += 1;
    }
  }
  return [r, g, b, a];
}

/**
 * Renders one icon. `paint(x, y)` returns the colour of a sub-pixel as [r, g, b], or null
 * for transparent. Each pixel averages its sub-pixels, so an edge is a blend, not a step.
 */
function render(size, paint) {
  const out = Buffer.alloc(size * size * 4);
  const n = SAMPLES * SAMPLES;
  for (let py = 0; py < size; py++) {
    for (let px = 0; px < size; px++) {
      const [r, g, b, a] = samplePixel(paint, size, px, py);
      const o = (py * size + px) * 4;
      if (a > 0) {
        out[o] = Math.round(r / a);
        out[o + 1] = Math.round(g / a);
        out[o + 2] = Math.round(b / a);
      }
      out[o + 3] = Math.round((a / n) * 255);
    }
  }
  return out;
}

/** A monochrome glyph: white where `shape` is inside, transparent elsewhere. */
const glyph = (shape) => (x, y) => (shape(x, y) ? INK : null);

/** A key face: a rounded tile in the state colour, lit a little from the top. */
function keyTile(base) {
  const tile = inRoundRect(0.02, 0.02, 0.98, 0.98, 0.14);
  return (x, y) => {
    if (!tile(x, y)) return null;
    const shade = SHADE_TOP - SHADE_SLOPE * y;
    return base.map((c) => Math.min(255, Math.round(c * shade)));
  };
}

/**
 * The plugin icon: the polyemesis bars mark, web/public/favicon.svg, in its own
 * colours on its own dark rounded tile, so the Stream Deck app shows the same mark
 * as the browser tab and the site.
 */
function brandTile() {
  const tile = inRoundRect(0, 0, 1, 1, FAVICON.radius);
  return (x, y) => {
    if (!tile(x, y)) return null;
    const bar = FAVICON.bars.find((b) => b.shape(x, y));
    return bar ? bar.colour : FAVICON.ground;
  };
}

// ---- glyphs --------------------------------------------------------------

// Destination: a transmitter with two broadcast arcs.
const GLYPH = {
  destination: any(
    inCircle(0.5, 0.62, 0.1),
    inArc(0.5, 0.62, 0.3, 0.09, 225, 315),
    inArc(0.5, 0.62, 0.46, 0.09, 225, 315),
  ),
  // Go live: a play triangle.
  "go-live": inTriangle([
    [0.34, 0.24],
    [0.34, 0.76],
    [0.8, 0.5],
  ]),
  // Stop all: a solid stop square.
  "stop-all": inRoundRect(0.26, 0.26, 0.74, 0.74, 0.06),
  // Stop destination: a stop square with a dot marking a single target.
  "stop-destination": any(inRoundRect(0.22, 0.3, 0.6, 0.68, 0.05), inCircle(0.76, 0.3, 0.1)),
  // Dump delay: a skip-ahead mark, two triangles and a bar, for jumping past the buffered programme.
  "delay-dump": any(
    inTriangle([
      [0.14, 0.26],
      [0.14, 0.74],
      [0.44, 0.5],
    ]),
    inTriangle([
      [0.44, 0.26],
      [0.44, 0.74],
      [0.74, 0.5],
    ]),
    inRoundRect(0.76, 0.26, 0.86, 0.74, 0.03),
  ),
  // Failover: two opposing arrows.
  failover: any(
    inCapsule(0.22, 0.36, 0.7, 0.36, 0.08),
    inTriangle([
      [0.7, 0.2],
      [0.82, 0.36],
      [0.7, 0.52],
    ]),
    inCapsule(0.3, 0.64, 0.78, 0.64, 0.08),
    inTriangle([
      [0.3, 0.48],
      [0.18, 0.64],
      [0.3, 0.8],
    ]),
  ),
  // Meter: three bars at different heights.
  meter: any(
    inRoundRect(0.18, 0.5, 0.36, 0.82, 0.03),
    inRoundRect(0.42, 0.26, 0.6, 0.82, 0.03),
    inRoundRect(0.66, 0.4, 0.84, 0.82, 0.03),
  ),
  // Chat poll: three horizontal result bars of different lengths, as the poll widget draws them.
  poll: any(
    inRoundRect(0.16, 0.2, 0.84, 0.34, 0.04),
    inRoundRect(0.16, 0.43, 0.6, 0.57, 0.04),
    inRoundRect(0.16, 0.66, 0.42, 0.8, 0.04),
  ),
  // Viewers: two people, a head and shoulders each, the one in front a little larger.
  viewers: any(
    inCircle(0.36, 0.36, 0.13),
    minus(inCircle(0.36, 0.84, 0.26), inRoundRect(0, 0.84, 1, 1, 0)),
    inCircle(0.68, 0.3, 0.1),
    minus(inCircle(0.68, 0.72, 0.2), inRoundRect(0, 0.72, 1, 1, 0)),
  ),
  // Stream status: the Neo's Infobar, a wide bar with a lamp and a line of text.
  status: any(
    minus(inRoundRect(0.08, 0.28, 0.92, 0.72, 0.1), inRoundRect(0.15, 0.36, 0.85, 0.64, 0.05)),
    inCircle(0.31, 0.5, 0.08),
    inCapsule(0.47, 0.5, 0.72, 0.5, 0.08),
  ),
  // Record: a solid disc.
  record: inCircle(0.5, 0.5, 0.3),
  // Routing preset: three sliders with knobs set at different points.
  preset: any(
    inCapsule(0.16, 0.3, 0.84, 0.3, 0.06),
    inCapsule(0.16, 0.5, 0.84, 0.5, 0.06),
    inCapsule(0.16, 0.7, 0.84, 0.7, 0.06),
    inCircle(0.3, 0.3, 0.1),
    inCircle(0.66, 0.5, 0.1),
    inCircle(0.44, 0.7, 0.1),
  ),
};

// A loudspeaker: a box and its cone, on the left half, so a mark beside it reads as its sound.
const SPEAKER = any(
  inRoundRect(0.1, 0.38, 0.32, 0.62, 0.03),
  inTriangle([
    [0.26, 0.38],
    [0.52, 0.16],
    [0.52, 0.84],
  ]),
  inTriangle([
    [0.26, 0.38],
    [0.26, 0.62],
    [0.52, 0.84],
  ]),
);
// Track mute: the speaker with its sound.
GLYPH["track-mute"] = any(SPEAKER, inArc(0.54, 0.5, 0.16, 0.08, 50, 130), inArc(0.54, 0.5, 0.32, 0.08, 50, 130));
// Track gain: a knob with its pointer, inside a travel arc.
GLYPH["track-gain"] = any(
  minus(inCircle(0.5, 0.54, 0.26), inCapsule(0.5, 0.54, 0.66, 0.38, 0.08)),
  inArc(0.5, 0.54, 0.4, 0.07, 0, 135),
  inArc(0.5, 0.54, 0.4, 0.07, 225, 360),
);

// THE POLYEMESIS MARK: five rounded bars, transcribed from web/public/favicon.svg
// (viewBox 0 0 22 22, one rect per bar). Coordinates are divided by 22 into this
// file's unit square. The plugin icon draws them in their colours on the
// favicon's ground; the category icon, which the SDK requires monochrome #FFFFFF
// on transparent, draws the same bars in white with no tile.
const hex = (h) => [1, 3, 5].map((i) => Number.parseInt(h.slice(i, i + 2), 16));
const FAVICON_BARS = [
  // x, y, width, height, fill -- as written in favicon.svg; every bar has rx = width / 2.
  [2.5, 8, 2.5, 6, "#5b7fc7"],
  [6.2, 4, 2.5, 14, "#5b7fc7"],
  [9.9, 6.5, 2.5, 9, "#3ecf6d"],
  [13.6, 2.5, 2.5, 17, "#3ecf6d"],
  [17.3, 7, 2.5, 8, "#45b5d0"],
];
const FAVICON = {
  ground: hex("#0b0d11"),
  radius: 4 / 22,
  bars: FAVICON_BARS.map(([x, y, w, h, fill]) => ({
    shape: inRoundRect(x / 22, y / 22, (x + w) / 22, (y + h) / 22, w / 2 / 22),
    colour: hex(fill),
  })),
};
const BARS_MARK = any(...FAVICON.bars.map((b) => b.shape));

// Status marks that replace the action glyph on some faces, so the face says the state, not the action.
const STATUS_GLYPH = {
  // HALTED: DISK -- a drive, with its slot and activity light cut out.
  halted: minus(
    inRoundRect(0.08, 0.28, 0.92, 0.72, 0.1),
    any(inCapsule(0.22, 0.5, 0.56, 0.5, 0.09), inCircle(0.75, 0.5, 0.07)),
  ),
  // Needs admin -- a padlock: shackle over a body with a keyhole.
  needsAdmin: any(
    inArc(0.5, 0.42, 0.2, 0.1, 270, 360),
    inArc(0.5, 0.42, 0.2, 0.1, 0, 90),
    inCapsule(0.3, 0.42, 0.3, 0.52, 0.1),
    inCapsule(0.7, 0.42, 0.7, 0.52, 0.1),
    minus(
      inRoundRect(0.2, 0.5, 0.8, 0.9, 0.07),
      any(inCircle(0.5, 0.64, 0.07), inCapsule(0.5, 0.64, 0.5, 0.78, 0.06)),
    ),
  ),
  // Muted -- the speaker, crossed out.
  muted: any(SPEAKER, inCapsule(0.62, 0.36, 0.9, 0.64, 0.09), inCapsule(0.62, 0.64, 0.9, 0.36, 0.09)),
  // Applied by restart -- a circular arrow, the reconnect the viewer saw.
  restarted: any(
    inArc(0.5, 0.52, 0.28, 0.1, 60, 360),
    inTriangle([
      [0.5, 0.1],
      [0.5, 0.38],
      [0.68, 0.24],
    ]),
  ),
  // Not available here -- a circle with a bar through it.
  unavailable: any(inRing(0.5, 0.5, 0.3, 0.1), inCapsule(0.3, 0.3, 0.7, 0.7, 0.1)),
};

// ---- png -----------------------------------------------------------------

const CRC_TABLE = Array.from({ length: 256 }, (_, n) => {
  let c = n;
  for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
  return c >>> 0;
});
function crc32(buf) {
  let c = 0xffffffff;
  for (const b of buf) c = CRC_TABLE[(c ^ b) & 0xff] ^ (c >>> 8);
  return (c ^ 0xffffffff) >>> 0;
}
function chunk(type, data) {
  const len = Buffer.alloc(4);
  len.writeUInt32BE(data.length);
  const body = Buffer.concat([Buffer.from(type, "ascii"), data]);
  const crc = Buffer.alloc(4);
  crc.writeUInt32BE(crc32(body));
  return Buffer.concat([len, body, crc]);
}

/** An RGBA PNG from a raw buffer of size*size*4 bytes. */
function encodePng(size, rgba) {
  const stride = size * 4;
  const raw = Buffer.alloc((stride + 1) * size);
  for (let y = 0; y < size; y++) {
    raw[y * (stride + 1)] = 0;
    rgba.copy(raw, y * (stride + 1) + 1, y * stride, (y + 1) * stride);
  }
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(size, 0);
  ihdr.writeUInt32BE(size, 4);
  ihdr.set([8, 6, 0, 0, 0], 8);
  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    chunk("IHDR", ihdr),
    chunk("IDAT", deflateSync(raw, { level: 9 })),
    chunk("IEND", Buffer.alloc(0)),
  ]);
}

function write(rel, size, paint) {
  const file = join(ROOT, rel);
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, encodePng(size, render(size, paint)));
}

// ---- the set -------------------------------------------------------------

// Each key action has its own set of state faces, one per KEY_STATE entry, in its order (src/render.ts).
// A face is the state tile with the action's glyph as a badge in the top-left corner, clear
// of the centred title text. The halted, needs-admin, muted, restarted and unavailable faces
// carry a status mark instead (a drive, a padlock, a crossed speaker, a circular arrow, a
// barred circle), so those states are faces of their own and never the generic error or warn
// tile. Only the record key ever shows halted, and only the track mute key shows the last
// three; every key has every face so the state indices line up across actions.
const KEY_ACTIONS = ["destination", "go-live", "stop-all", "stop-destination", "delay-dump", "record", "preset", "failover", "track-mute", "poll", "viewers"];
const BADGE = { x: 0.06, y: 0.06, s: 0.3 };

// The badge is drawn most of the way toward the state's TITLE colour, so on the bright
// warn tile it is dark like its title, and light on every other tile.
function badged(base, shape, ink) {
  const tile = keyTile(base);
  return (x, y) => {
    const c = tile(x, y);
    if (!c) return null;
    const bx = (x - BADGE.x) / BADGE.s;
    const by = (y - BADGE.y) / BADGE.s;
    if (bx >= 0 && bx <= 1 && by >= 0 && by <= 1 && shape(bx, by)) {
      return c.map((v, i) => Math.round(v + (ink[i] - v) * 0.85));
    }
    return c;
  };
}

for (const action of KEY_ACTIONS) {
  for (const [state, colour] of Object.entries(KEY_COLOURS)) {
    const shape = STATUS_GLYPH[state] ?? GLYPH[action];
    write(`keys/${action}/${state}.png`, 72, badged(colour, shape, TITLE_COLOURS[state]));
    write(`keys/${action}/${state}@2x.png`, 144, badged(colour, shape, TITLE_COLOURS[state]));
  }
}

for (const [name, shape] of Object.entries(GLYPH)) {
  write(`actions/${name}.png`, 20, glyph(shape));
  write(`actions/${name}@2x.png`, 40, glyph(shape));
}

write("category-icon.png", 28, glyph(BARS_MARK));
write("category-icon@2x.png", 56, glyph(BARS_MARK));
write("plugin-icon.png", 256, brandTile());
write("plugin-icon@2x.png", 512, brandTile());

console.log("wrote icons under", ROOT);
