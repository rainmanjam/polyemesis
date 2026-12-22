import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, expect, it } from "vitest";
import { bundledLicences } from "../scripts/licences.mjs";

let root: string;
beforeEach(() => {
  root = mkdtempSync(join(tmpdir(), "licences-"));
  for (const [dir, name] of [["node_modules/ws", "ws"], ["node_modules/@a/b", "@a/b"], ["node_modules/bare", "bare"]] as const) {
    mkdirSync(join(root, dir), { recursive: true });
    writeFileSync(join(root, dir, "package.json"), JSON.stringify({ name, version: "1.2.3", license: "MIT" }));
    if (name !== "bare") writeFileSync(join(root, dir, "LICENSE"), `Copyright ${name}`);
  }
});
afterEach(() => rmSync(root, { recursive: true, force: true }));

it("lists each bundled package once, with its licence text", () => {
  const text = bundledLicences(root, ["src/plugin.ts", "node_modules/ws/lib/a.js", "node_modules/ws/lib/b.js", "node_modules/@a/b/index.js"]);
  expect(text.match(/Copyright ws/g)).toHaveLength(1);
  expect(text).toContain("@a/b 1.2.3 (MIT)");
  expect(text).not.toContain("bare");
});

it("refuses a bundled package that has no licence file", () => {
  expect(() => bundledLicences(root, ["node_modules/bare/index.js"])).toThrow(/bare is in the bundle/);
});
