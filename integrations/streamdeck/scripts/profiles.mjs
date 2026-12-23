// The starter layouts bundled with the plugin, one .streamDeckProfile each, written here so they are
// reproducible: `npm run profiles` after changing a layout, and commit the files.
//
// Elgato documents no format for these, so it is copied from files Elgato ships: the Volume
// Controller plugin's Version 2.0 profiles (entry names with backslashes, the two manifests, their
// keys), and the app's Resources/DefaultProfiles/StreamDeckNeo_macDefault.streamDeckProfile for the
// Neo's model code and its Infobar controller.
//
// The layouts: only actions that need no destination chosen are ready to use (Go live, Stop all,
// Failover, Record, Viewers, Meter, and Dump delay, which unset dumps the whole programme on a hold).
// Chat poll says "Set the poll" until it has one. Destination keys and Track gain dials are left blank to fill in.
// Go live and Stop all never touch, and neither sits on or beside the top left key (a folder's Back),
// nor in a bottom corner (where page keys go, and next to a Neo's page buttons); the Mini is the exception.
//
// One for each Stream Deck of a fixed size. Mobile and Virtual decks are any size their owner chooses, and
// Elgato's app ships no default for them either. Model codes and grids are from Volume Controller and Resources/DefaultProfiles;
// the Pedal's and the Studio's, which it has no file for, are from Elgato's part numbers and device guide.
// The Galleon's file has two encoder rows for its two dials: adjustable actions on the first, displays on the second.
import { createHash } from "node:crypto";
import { readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const PLUGIN = "com.polyemesis.streamdeck";
const dir = join(dirname(fileURLToPath(import.meta.url)), "..", `${PLUGIN}.sdPlugin`);

/**
 * Keys and dials by "column,row", as the action's UUID after the plugin's. `blank` is the id of an empty default
 * page, and marks a deck whose file is Version 3.0: Volume Controller ships 3.0 for the + XL and the Galleon.
 */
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
  // Six keys leave no room to spare: Stop all takes a corner, which its hold makes safe.
  {
    name: "Polyemesis Mini",
    deviceType: 1,
    model: "20GAI9901",
    columns: 3,
    rows: 2,
    id: "67081a06-f7d1-4fc4-b489-a3c22ed37817",
    page: "b8ac08ba-292a-4a96-9d93-1d931491b62d",
    keys: {
      "0,0": "destination", "1,0": "viewers", "2,0": "go-live",
      "0,1": "stop-all", "1,1": "record", "2,1": "failover",
    },
  },
  // The bottom row is the user's own.
  {
    name: "Polyemesis XL",
    deviceType: 2,
    model: "20GAT9901",
    columns: 8,
    rows: 4,
    id: "488e0ecb-5698-4698-9c8f-e3920c8f195d",
    page: "ec2c4e2e-f8be-42c9-b6f3-9cd90368dbb5",
    keys: {
      "0,0": "destination", "1,0": "destination", "2,0": "destination", "3,0": "destination", "4,0": "destination",
      "5,0": "destination", "6,0": "destination", "7,0": "destination",
      "0,1": "track-mute", "1,1": "track-mute", "2,1": "track-mute", "3,1": "track-mute", "4,1": "preset",
      "5,1": "preset", "6,1": "preset", "7,1": "preset",
      "0,2": "viewers", "1,2": "poll", "2,2": "go-live", "3,2": "record", "5,2": "stop-all",
      "6,2": "failover", "7,2": "delay-dump",
    },
  },
  // No screen, and a foot rests on it: only mutes, which do nothing until a track is chosen.
  {
    name: "Polyemesis Pedal",
    deviceType: 5,
    model: "20GBF9901",
    columns: 3,
    rows: 1,
    id: "6ffbfe5d-de36-4d1f-9833-df4d36908307",
    page: "eb76970d-f4e9-4f85-b95c-713e4ad7782f",
    keys: {
      "0,0": "track-mute", "1,0": "track-mute", "2,0": "track-mute",
    },
  },
  {
    name: "Polyemesis Studio",
    deviceType: 10,
    model: "20GBO9901",
    columns: 16,
    rows: 2,
    id: "a87e23ba-71a7-4550-9dba-a3bc4873a524",
    page: "ac82ebea-b223-4640-82e3-e0a694a616bb",
    keys: {
      "0,0": "destination", "1,0": "destination", "2,0": "destination", "3,0": "destination", "4,0": "destination",
      "5,0": "destination", "6,0": "destination", "7,0": "destination", "8,0": "destination", "9,0": "destination",
      "10,0": "destination", "11,0": "destination", "12,0": "track-mute", "13,0": "track-mute", "14,0": "track-mute",
      "15,0": "track-mute",
      "1,1": "viewers", "3,1": "go-live", "5,1": "record", "7,1": "stop-all", "9,1": "failover",
      "11,1": "preset", "12,1": "preset", "13,1": "preset", "14,1": "preset",
    },
    dials: {
      "0,0": "track-gain", "1,0": "track-gain",
    },
  },
  {
    name: "Polyemesis Galleon",
    deviceType: 12,
    model: "GRETSCH",
    blank: "17264818-490f-411e-8b43-a8b3a611f97a",
    columns: 3,
    rows: 4,
    id: "83331337-953d-486c-8758-220355a8a4db",
    page: "a6b79ce6-d8eb-47b0-b854-007e45247f34",
    keys: {
      "0,0": "destination", "1,0": "destination", "2,0": "destination",
      "0,1": "destination", "1,1": "viewers", "2,1": "go-live",
      "0,2": "record", "1,2": "failover", "2,2": "destination",
      "1,3": "stop-all",
    },
    dials: {
      "0,0": "meter", "1,0": "track-gain",
    },
  },
  // The bottom row is the user's own.
  {
    name: "Polyemesis + XL",
    deviceType: 13,
    model: "20GBX9901",
    blank: "691ee650-8ef6-4a65-af30-5ab48b2a5a78",
    columns: 9,
    rows: 4,
    id: "e84ea476-3805-41e4-8ae9-aac6e95e01a3",
    page: "1ecf52ff-0449-4e04-a922-eba0cd8465a4",
    keys: {
      "0,0": "destination", "1,0": "destination", "2,0": "destination", "3,0": "destination", "4,0": "destination",
      "5,0": "destination", "6,0": "destination", "7,0": "destination", "8,0": "destination",
      "0,1": "track-mute", "1,1": "track-mute", "2,1": "track-mute", "3,1": "track-mute", "4,1": "preset",
      "5,1": "preset", "6,1": "preset", "7,1": "preset",
      "0,2": "viewers", "1,2": "poll", "3,2": "go-live", "4,2": "record", "6,2": "stop-all",
      "7,2": "failover", "8,2": "delay-dump",
    },
    dials: {
      "0,0": "meter", "1,0": "viewers", "2,0": "track-gain", "3,0": "track-gain", "4,0": "track-gain",
      "5,0": "track-gain",
    },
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

/** An id for a placed action, the same on every run: a UUID made from where it sits. */
function actionId(profile, controller, at) {
  const h = createHash("sha256").update(`${profile}/${controller}/${at}`).digest("hex");
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-4${h.slice(13, 16)}-8${h.slice(17, 20)}-${h.slice(20, 32)}`;
}

/**
 * A Version 3.0 file's entries, as in Volume Controller's + XL and Galleon profiles: a package.json, forward
 * slashes, pages in folders named by their UUID, a blank default page, and an id and its plugin on every action.
 * The app version is that file's, older than the oldest app the plugin runs on.
 */
function version3(p, controllers) {
  const top = `Profiles/${p.id.toUpperCase()}.sdProfile/`;
  const root = {
    Device: { Model: p.model, UUID: "" },
    Name: p.name,
    Pages: { Current: "00000000-0000-0000-0000-000000000000", Default: p.blank, Pages: [p.page] },
    Version: "3.0",
  };
  const full = controllers.map(({ Actions, Type }) => ({
    Actions: Object.fromEntries(
      Object.entries(Actions).map(([at, { Name, Settings, State, States, UUID }]) => [
        at,
        {
          ActionID: actionId(p.id, Type, at),
          LinkedTitle: true,
          Name,
          Plugin: { Name: "Polyemesis", UUID: PLUGIN, Version: "0.19.0.0" },
          Resources: null,
          Settings,
          State,
          States,
          UUID,
        },
      ]),
    ),
    Type,
  }));
  const page = (id, Controllers) => {
    const folder = `${top}Profiles/${id.toUpperCase()}/`;
    return [
      [folder, ""],
      [`${folder}Images/`, ""],
      [`${folder}manifest.json`, JSON.stringify({ Controllers, Icon: "", Name: "" })],
    ];
  };
  return [
    [
      "package.json",
      JSON.stringify({
        AppVersion: "7.3.1.22604",
        DeviceModel: p.model,
        DeviceSettings: null,
        FormatVersion: 1,
        OSType: "Windows",
        OSVersion: "10.0.22631",
        RequiredPlugins: [PLUGIN],
      }),
    ],
    ["Profiles/", ""],
    [top, ""],
    [`${top}manifest.json`, JSON.stringify(root)],
    [`${top}Profiles/`, ""],
    ...page(p.page, full),
    ...page(p.blank, controllers.map(({ Type }) => ({ Actions: {}, Type }))),
  ];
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
      if (p.blank) return [`${p.name}.streamDeckProfile`, zip(version3(p, controllers))];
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
