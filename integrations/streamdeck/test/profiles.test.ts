// The bundled starter layouts (*.streamDeckProfile). Elgato documents no format for them, so the
// shape asserted here is written out from files Elgato ships: the Volume Controller plugin's
// Version 2.0 profiles, and the app's own Resources/DefaultProfiles for the Neo model and slot.
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { PROFILES, pageFolder, profileFiles } from "../scripts/profiles.mjs";

const plugin = join(dirname(fileURLToPath(import.meta.url)), "..", "com.polyemesis.streamdeck.sdPlugin");
const manifest = JSON.parse(readFileSync(join(plugin, "manifest.json"), "utf8")) as {
  Actions: { UUID: string; Name: string; Controllers: string[]; States: object[] }[];
  Profiles?: { Name: string; DeviceType: number; Readonly: boolean; AutoInstall: boolean; DontAutoSwitchWhenInstalled: boolean }[];
};

/** A stored-only zip, read from its local headers. */
function unzip(zip: Buffer) {
  const entries: { name: string; method: number; flags: number; data: Buffer }[] = [];
  for (let at = 0; zip.readUInt32LE(at) === 0x04034b50; ) {
    const flags = zip.readUInt16LE(at + 6);
    const method = zip.readUInt16LE(at + 8);
    const size = zip.readUInt32LE(at + 18);
    const nameLength = zip.readUInt16LE(at + 26);
    const start = at + 30 + nameLength + zip.readUInt16LE(at + 28);
    const name = zip.toString("utf8", at + 30, at + 30 + nameLength);
    entries.push({ name, method, flags, data: zip.subarray(start, start + size) });
    at = start + size;
  }
  return entries;
}

type Action = { Name: string; Settings: unknown; State: number; States: object[]; UUID: string };
type Page = { Controllers: { Actions: Record<string, Action>; Type: string }[] };
type Root = { Device: { Model: string; UUID: string }; Name: string; PreconfiguredName: string; InstalledByPluginUUID: string; Pages: { Current: string; Pages: string[] }; Version: string };

function read(name: string) {
  const entries = unzip(readFileSync(join(plugin, `${name}.streamDeckProfile`)));
  const manifests = entries.filter((e) => e.name.endsWith("manifest.json"));
  // The root, the page, and in a Version 3.0 file the blank default page.
  expect(manifests).toHaveLength(entries[0]!.name === "package.json" ? 3 : 2);
  return { entries, root: JSON.parse(manifests[0]!.data.toString()) as Root, page: JSON.parse(manifests[1]!.data.toString()) as Page };
}

const MODELS: { name: string; deviceType: number; model: string; columns: number; rows: number; types: string[]; v3?: true }[] = [
  { name: "Polyemesis", deviceType: 0, model: "20GBA9901", columns: 5, rows: 3, types: ["Keypad"] },
  { name: "Polyemesis +", deviceType: 7, model: "20GBD9901", columns: 4, rows: 2, types: ["Keypad", "Encoder"] },
  { name: "Polyemesis Neo", deviceType: 9, model: "20GBJ9901", columns: 4, rows: 2, types: ["Neo", "Keypad"] },
  { name: "Polyemesis Mini", deviceType: 1, model: "20GAI9901", columns: 3, rows: 2, types: ["Keypad"] },
  { name: "Polyemesis XL", deviceType: 2, model: "20GAT9901", columns: 8, rows: 4, types: ["Keypad"] },
  { name: "Polyemesis Pedal", deviceType: 5, model: "20GBF9901", columns: 3, rows: 1, types: ["Keypad"] },
  { name: "Polyemesis Studio", deviceType: 10, model: "20GBO9901", columns: 16, rows: 2, types: ["Keypad", "Encoder"] },
  { name: "Polyemesis Galleon", deviceType: 12, model: "GRETSCH", columns: 3, rows: 4, types: ["Keypad", "Encoder"], v3: true },
  { name: "Polyemesis + XL", deviceType: 13, model: "20GBX9901", columns: 9, rows: 4, types: ["Keypad", "Encoder"], v3: true },
];
const DIALS: Record<string, number> = { "Polyemesis +": 4, "Polyemesis Studio": 2, "Polyemesis Galleon": 2, "Polyemesis + XL": 6 };
const action = (short: string) => `com.polyemesis.streamdeck.${short}`;

/** What Volume Controller's + XL and Galleon profiles hold, entry by entry and key by key. */
function expectVersion3(m: (typeof MODELS)[number]) {
  const { entries, root, page } = read(m.name);
  const json = (e: { data: Buffer }) => JSON.parse(e.data.toString()) as Record<string, unknown>;
  const pages = root.Pages as unknown as { Current: string; Default: string; Pages: string[] };
  const top = entries[2]!.name;
  expect(top).toMatch(/^Profiles\/[0-9A-F]{8}-[0-9A-F]{4}-4[0-9A-F]{3}-[89AB][0-9A-F]{3}-[0-9A-F]{12}\.sdProfile\/$/);
  const folder = (id: string) => ["", "Images/", "manifest.json"].map((f) => `${top}Profiles/${id.toUpperCase()}/${f}`);
  expect(entries.map((e) => e.name)).toEqual([
    "package.json", "Profiles/", top, `${top}manifest.json`, `${top}Profiles/`, ...folder(pages.Pages[0]!), ...folder(pages.Default),
  ]);
  expect(Object.keys(json(entries[0]!))).toEqual(
    ["AppVersion", "DeviceModel", "DeviceSettings", "FormatVersion", "OSType", "OSVersion", "RequiredPlugins"],
  );
  expect(json(entries[0]!)).toMatchObject({ DeviceModel: m.model, FormatVersion: 1, RequiredPlugins: ["com.polyemesis.streamdeck"] });
  expect(Object.keys(root)).toEqual(["Device", "Name", "Pages", "Version"]);
  expect([root.Device.Model, root.Name, root.Version]).toEqual([m.model, m.name, "3.0"]);
  expect(pages.Current).toBe("00000000-0000-0000-0000-000000000000");
  expect(pages.Pages).toHaveLength(1);
  expect(pages.Pages).not.toContain(pages.Default);
  expect(Object.keys(page)).toEqual(["Controllers", "Icon", "Name"]);
  expect(page.Controllers.map((c) => c.Type)).toEqual(m.types);
  expect(json(entries.at(-1)!).Controllers).toEqual(m.types.map((Type) => ({ Actions: {}, Type })));
  const ids = page.Controllers.flatMap((c) => Object.values(c.Actions).map((a) => (a as unknown as { ActionID: string }).ActionID));
  expect(new Set(ids).size).toBe(ids.length);
  for (const id of ids) expect(id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-8[0-9a-f]{3}-[0-9a-f]{12}$/);
}

describe("page folder names", () => {
  // UUID and folder pairs read from Elgato's files: the three Volume Controller profiles, and the
  // app's Neo default profile, the one with a W in it.
  it.each([
    ["b22efbb6-20d8-4c72-9609-edad1d93aaa8", "M8NFNDH0R16755G9TMMHR4TAL0Z"],
    ["9cb0b89b-2b37-43c2-9f08-7a31be82bd56", "JIOBH6PB6T1S57O8F8ORT0LTAOZ"],
    ["61d1eb3b-6084-425d-8886-8cf121c1b061", "C78VMER0GH15R246HJOI3GDGC4Z"],
    ["9a3bd784-aeb1-4a35-8618-293e75e00cc3", "J8TTF15EM553B1GO54W7BO0COCZ"],
  ])("%s is %s", (uuid, folder) => expect(pageFolder(uuid)).toBe(folder));
});

describe("bundled profiles", () => {
  it("are what the generator writes, byte for byte", () => {
    const files = profileFiles();
    expect([...files.keys()]).toEqual(MODELS.map((m) => `${m.name}.streamDeckProfile`));
    for (const [file, bytes] of files) expect(readFileSync(join(plugin, file)).equals(bytes), file).toBe(true);
  });

  it("are listed in the manifest, and installing one never switches the deck to it", () => {
    expect(manifest.Profiles).toEqual(
      MODELS.map((m) => ({ Name: m.name, DeviceType: m.deviceType, Readonly: false, DontAutoSwitchWhenInstalled: true, AutoInstall: true })),
    );
    expect(PROFILES.map((p) => p.name)).toEqual(MODELS.map((m) => m.name));
  });

  describe.each(MODELS)("$name", (m) => {
    it("has Elgato's entries and key sets", () => {
      if (m.v3) return expectVersion3(m);
      const { entries, root, page } = read(m.name);
      const top = entries[0]!.name;
      expect(top).toMatch(/^[0-9A-F]{8}-[0-9A-F]{4}-4[0-9A-F]{3}-[89AB][0-9A-F]{3}-[0-9A-F]{12}\.sdProfile\\$/);
      const folder = `${top}Profiles\\${pageFolder(root.Pages.Current)}\\`;
      expect(entries.map((e) => e.name)).toEqual([top, `${top}manifest.json`, `${top}Profiles\\`, folder, `${folder}Images\\`, `${folder}manifest.json`]);
      for (const e of entries) expect([e.method === 0 || e.method === 8, e.flags]).toEqual([true, 0]);

      expect(Object.keys(root)).toEqual(["Device", "InstalledByPluginUUID", "Name", "Pages", "PreconfiguredName", "Version"]);
      expect(root.Device).toEqual({ Model: m.model, UUID: "" });
      expect(root.InstalledByPluginUUID).toBe("com.polyemesis.streamdeck");
      expect([root.Name, root.PreconfiguredName, root.Version]).toEqual([m.name, m.name, "2.0"]);
      expect(root.Pages).toEqual({ Current: root.Pages.Current, Pages: [root.Pages.Current] });

      expect(Object.keys(page)).toEqual(["Controllers"]);
      expect(page.Controllers.map((c) => c.Type)).toEqual(m.types);
      for (const c of page.Controllers) expect(Object.keys(c)).toEqual(["Actions", "Type"]);
    });

    it("places only this plugin's actions, unset, where they fit, with nothing over their faces", () => {
      for (const c of read(m.name).page.Controllers) {
        for (const [at, a] of Object.entries(c.Actions)) {
          const [column, row] = at.split(",").map(Number) as [number, number];
          expect(column, at).toBeLessThan(m.columns);
          expect(row, at).toBeLessThan(c.Type === "Encoder" ? 1 : m.rows);
          expect(Object.keys(a)).toEqual(
            m.v3
              ? ["ActionID", "LinkedTitle", "Name", "Plugin", "Resources", "Settings", "State", "States", "UUID"]
              : ["Name", "Settings", "State", "States", "UUID"],
          );
          const declared = manifest.Actions.find((d) => d.UUID === a.UUID);
          expect(declared, a.UUID).toBeDefined();
          expect(declared!.Controllers).toContain(c.Type);
          expect(a.Name).toBe(declared!.Name);
          // No title, colour or font of its own: the plugin draws the face and sets the title.
          // One entry per state the action declares, as every profile Elgato ships has.
          expect([a.Settings, a.State, a.States]).toEqual([{}, 0, declared!.States.map(() => ({}))]);
        }
      }
    });

    it("keeps Go live and Stop all apart and away from where page and folder controls sit", () => {
      const keys = read(m.name).page.Controllers.find((c) => c.Type === "Keypad")!.Actions;
      const at = (short: string) => Object.entries(keys).filter(([, a]) => a.UUID === action(short)).map(([k]) => k.split(",").map(Number) as [number, number]);
      if (m.name === "Polyemesis Pedal") {
        // A foot rests on it and it shows nothing: only mutes, never a key that starts or stops anything.
        expect(new Set(Object.values(keys).map((a) => a.UUID))).toEqual(new Set([action("track-mute")]));
        return;
      }
      const [[goX, goY]] = at("go-live") as [[number, number]];
      const [[stopX, stopY]] = at("stop-all") as [[number, number]];
      expect(Math.max(Math.abs(goX - stopX), Math.abs(goY - stopY))).toBeGreaterThan(1);
      // Top left is a folder's Back key, with its two neighbours; the bottom corners take page keys,
      // and on a Neo sit beside its two page buttons.
      const near = ["0,0", "1,0", "0,1", `0,${m.rows - 1}`, `${m.columns - 1},${m.rows - 1}`];
      // The Mini's six keys leave no such place for both. Go live keeps to the rule; Stop all, which has to be
      // held for 1.5 s, takes the corner furthest from it.
      const mini = m.name === "Polyemesis Mini";
      if (mini) expect([stopX, stopY]).toEqual([0, 1]);
      for (const where of [`${goX},${goY}`, ...(mini ? [] : [`${stopX},${stopY}`])]) expect(near).not.toContain(where);
      for (const short of ["failover", "record"]) expect(at(short)).toHaveLength(1);
      // The + shows viewers on a dial, so its key goes to a fourth destination.
      expect(at("viewers")).toHaveLength(m.deviceType === 7 ? 0 : 1);
      expect(at("destination").length).toBeGreaterThan(0);
    });

    it("holds no address, token or email", () => {
      const { root, page } = read(m.name);
      // The ids the generator fixes; anything else long and random-looking is a finding.
      const placed = page.Controllers.flatMap((c) => Object.values(c.Actions)) as unknown as { ActionID?: string; Plugin?: { Version: string } }[];
      const pages = root.Pages as unknown as { Current: string; Default?: string; Pages: string[] };
      const ids = new Set([pages.Current, pages.Default, ...pages.Pages, ...placed.flatMap((a) => [a.ActionID, a.Plugin?.Version])]);
      for (const a of placed) if (a.Plugin) expect(a.Plugin.Version).toBe("0.19.0.0");
      const strings: string[] = [];
      JSON.stringify([root, page], (_, v) => (typeof v === "string" && !ids.has(v) ? (strings.push(v), v) : v));
      for (const s of strings) {
        expect(s).not.toMatch(/:\/\/|@|\b\d{1,3}(\.\d{1,3}){3}\b|localhost|\.(com|net|org|io|local)\b(?!\.streamdeck)|[A-Za-z0-9_-]{24,}/);
      }
    });
  });

  it("the + has the Meter, Viewers and unset Track gain dials", () => {
    const dials = read("Polyemesis +").page.Controllers.find((c) => c.Type === "Encoder")!.Actions;
    expect(Object.fromEntries(Object.entries(dials).map(([at, a]) => [at, a.UUID]))).toEqual({
      "0,0": action("meter"), "1,0": action("viewers"), "2,0": action("track-gain"), "3,0": action("track-gain"),
    });
  });

  it("gives every dial a deck has something to do", () => {
    for (const m of MODELS) {
      const dials = read(m.name).page.Controllers.find((c) => c.Type === "Encoder")?.Actions ?? {};
      expect(Object.keys(dials), m.name).toEqual(Array.from({ length: DIALS[m.name] ?? 0 }, (_, i) => `${i},0`));
    }
  });

  it("leaves the Neo Infobar empty", () => {
    expect(read("Polyemesis Neo").page.Controllers[0]).toEqual({ Actions: {}, Type: "Neo" });
  });
});
