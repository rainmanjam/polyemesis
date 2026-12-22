// The licence text of every npm package whose code esbuild put in the bundle.
// Throws when a package has no licence file: shipping its code without the
// notice its licence asks for is the mistake this exists to prevent.
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";

/** @param {string} root @param {string[]} inputs bundled files, relative to root */
export function bundledLicences(root, inputs) {
  const dirs = new Set();
  for (const f of inputs) {
    const m = /^(.*node_modules\/(?:@[^/]+\/)?[^/]+)\//.exec(f.replaceAll("\\", "/"));
    if (m) dirs.add(m[1]);
  }
  const parts = [...dirs].sort((a, b) => a.localeCompare(b, "en")).map((dir) => {
    const { name, version, license } = JSON.parse(readFileSync(join(root, dir, "package.json"), "utf8"));
    const file = readdirSync(join(root, dir)).find((f) => /^licen[cs]e/i.test(f));
    if (!file) throw new Error(`${name} is in the bundle but has no licence file`);
    return `${name} ${version} (${license})\n\n${readFileSync(join(root, dir, file), "utf8").trim()}\n`;
  });
  const rule = `\n${"-".repeat(72)}\n\n`;
  return `This plugin contains code from the packages below.\n\n${parts.join(rule)}`;
}
