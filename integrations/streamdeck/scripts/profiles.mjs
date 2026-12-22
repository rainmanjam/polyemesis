// The starter layouts bundled with the plugin, one .streamDeckProfile each, written here so they are
// reproducible: `npm run profiles` after changing a layout, and commit the files.
//
// Elgato documents no format for these, so it is copied from files Elgato ships: the Volume
// Controller plugin's Version 2.0 profiles (entry names with backslashes, the two manifests, their
// keys), and the app's Resources/DefaultProfiles/StreamDeckNeo_macDefault.streamDeckProfile for the
// Neo's model code and its Infobar controller.
//
// The layouts: only actions that need no destination chosen are ready to use (Go live, Stop all,
// Failover, Record, Viewers, Meter). Destination keys and Track gain dials are left blank to fill in.
// Go live and Stop all never touch, and neither sits on or beside the top left key (a folder's Back),
// nor in a bottom corner (where page keys go, and next to a Neo's page buttons).
import { readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const PLUGIN = "com.polyemesis.streamdeck";
const dir = join(dirname(fileURLToPath(import.meta.url)), "..", `${PLUGIN}.sdPlugin`);

/** Keys and dials by "column,row", as the action's UUID after the plugin's. */
export const PROFILES = [
  {
    name: "Polyemesis",
    deviceType: 0,
    model: "20GBA9901",
    columns: 5,
    rows: 3,
    id: "3f6b0c2a-5d1e-4a7b-9c84-2e9a7d10b6f1",
    page: "a41d8e57-0b3c-4f92-8a6d-5c17e2b94d08",
    keys: {
      "0,0": "destination", "1,0": "destination", "2,0": "destination", "3,0": "destination", "4,0": "destination",
      "0,1": "viewers", "1,1": "go-live", "2,1": "record", "3,1": "stop-all", "4,1": "failover",
    },
  },
  {
    name: "Polyemesis +",
    deviceType: 7,
    model: "20GBD9901",
    columns: 4,
    rows: 2,
    id: "7c2e91b4-8a0f-4d36-b5c1-94f3a6e8207d",
    page: "d5908b3e-6f24-4c1a-97e0-1b8d4a2c5f73",
    keys: {
      "0,0": "destination", "1,0": "destination", "2,0": "destination", "3,0": "go-live",
      "0,1": "record", "1,1": "stop-all", "2,1": "failover", "3,1": "destination",
    },
    dials: { "0,0": "meter", "1,0": "viewers", "2,0": "track-gain", "3,0": "track-gain" },
  },
  {
    name: "Polyemesis Neo",
    deviceType: 9,
    model: "20GBJ9901",
    columns: 4,
    rows: 2,
    id: "e8a3540f-1c7d-4b29-a6f8-03d9b7c14e52",
    page: "1b7f4c96-3a58-4e0d-bc25-8e60f9d3a417",
    keys: {
      "0,0": "destination", "1,0": "destination", "2,0": "viewers", "3,0": "go-live",
      "0,1": "record", "1,1": "stop-all", "2,1": "failover", "3,1": "destination",
    },
    // The Infobar, left empty.
    infobar: true,
  },
];

/**
 * A page's folder name: its UUID in base32hex, with V then U shifted up a letter, and a Z. Read off
 * Elgato's files; test/profiles.test.ts holds the pairs.
 */
export function pageFolder(uuid) {
  const bits = BigInt(`0x${uuid.replaceAll("-", "")}`) << 2n;
  let name = "";
  for (let shift = 125n; shift >= 0n; shift -= 5n) name += "0123456789ABCDEFGHIJKLMNOPQRSTUV"[Number((bits >> shift) & 31n)];
  return `${name.replaceAll("V", "W").replaceAll("U", "V")}Z`;
}

const CRC = Uint32Array.from({ length: 256 }, (_, n) => {
  let c = n;
  for (let i = 0; i < 8; i++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
  return c >>> 0;
});
const crc32 = (data) => (data.reduce((c, b) => CRC[(c ^ b) & 255] ^ (c >>> 8), 0xffffffff) ^ 0xffffffff) >>> 0;

/** 2026-01-01 00:00, the one timestamp every entry carries. */
const DOS_DATE = ((2026 - 1980) << 9) | (1 << 5) | 1;

/**
 * A zip with every entry stored, not deflated: deflate's bytes differ between zlib builds, and the
 * committed files are compared byte for byte.
 */
function zip(entries) {
  const local = [];
  const central = [];
  let offset = 0;
  for (const [name, text] of entries) {
    const path = Buffer.from(name);
    const data = Buffer.from(text);
    // The fields both headers share: version, flags, method, time, date, CRC, sizes, name length.
    const fields = Buffer.alloc(26);
    fields.writeUInt16LE(20, 0);
    fields.writeUInt16LE(DOS_DATE, 8);
    fields.writeUInt32LE(crc32(data), 10);
    fields.writeUInt32LE(data.length, 14);
    fields.writeUInt32LE(data.length, 18);
    fields.writeUInt16LE(path.length, 22);
    const head = Buffer.alloc(4);
    head.writeUInt32LE(0x04034b50);
    local.push(head, fields, path, data);
    const entry = Buffer.alloc(6);
    entry.writeUInt32LE(0x02014b50);
    const tail = Buffer.alloc(14);
    tail.writeUInt32LE(offset, 10);
    central.push(entry, fields, tail, path);
    offset += 30 + path.length + data.length;
  }
  const directory = Buffer.concat(central);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(entries.length, 8);
  end.writeUInt16LE(entries.length, 10);
  end.writeUInt32LE(directory.length, 12);
  end.writeUInt32LE(offset, 16);
  return Buffer.concat([...local, directory, end]);
}

/** The files to commit, by name. Each action's display name comes from the manifest. */
export function profileFiles() {
  const actions = new Map(JSON.parse(readFileSync(join(dir, "manifest.json"), "utf8")).Actions.map((a) => [a.UUID, a]));
  // One entry per declared state, as in Elgato's own. No title, image or colour of the profile's own:
  // each would cover what the plugin draws.
  const place = (cells) =>
    Object.fromEntries(
      Object.entries(cells).map(([at, short]) => {
        const UUID = `${PLUGIN}.${short}`;
        const { Name, States } = actions.get(UUID);
        return [at, { Name, Settings: {}, State: 0, States: States.map(() => ({})), UUID }];
      }),
    );
  return new Map(
    PROFILES.map((p) => {
      const controllers = [
        ...(p.infobar ? [{ Actions: {}, Type: "Neo" }] : []),
        { Actions: place(p.keys), Type: "Keypad" },
        ...(p.dials ? [{ Actions: place(p.dials), Type: "Encoder" }] : []),
      ];
      const root = {
        Device: { Model: p.model, UUID: "" },
        InstalledByPluginUUID: PLUGIN,
        Name: p.name,
        Pages: { Current: p.page, Pages: [p.page] },
        PreconfiguredName: p.name,
        Version: "2.0",
      };
      const top = `${p.id.toUpperCase()}.sdProfile\\`;
      const folder = `${top}Profiles\\${pageFolder(p.page)}\\`;
      return [
        `${p.name}.streamDeckProfile`,
        zip([
          [top, ""],
          [`${top}manifest.json`, JSON.stringify(root)],
          [`${top}Profiles\\`, ""],
          [folder, ""],
          [`${folder}Images\\`, ""],
          [`${folder}manifest.json`, JSON.stringify({ Controllers: controllers })],
        ]),
      ];
    }),
  );
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  for (const [file, bytes] of profileFiles()) writeFileSync(join(dir, file), bytes);
  console.log(`wrote ${PROFILES.length} profiles`);
}
