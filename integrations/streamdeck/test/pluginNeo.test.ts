import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { sendDialIcon, sendFeedback, sendLayout, valueSize } from "../src/feedback.js";
import { emsOf } from "../src/render.js";

// The adapter's half of the Infobar: a Neo action is neither a key nor a dial, and must still get its
// layout and its feedback. plugin.ts connects on import, so the branch it takes lives in feedback.ts.

function action(kind: "key" | "dial" | "neo") {
  const calls: unknown[] = [];
  const a = {
    isDial: () => kind === "dial",
    isNeoInfobar: () => kind === "neo",
    setFeedbackLayout: async (l: string) => void calls.push(l),
    setFeedback: async (f: unknown) => void calls.push(f),
  };
  return { a, calls };
}

describe("plugin adapter feedback", () => {
  it("reaches a Neo Infobar, layout and values", async () => {
    const { a, calls } = action("neo");
    await sendLayout(a, "layouts/status.json");
    await sendFeedback(a, { summary: "x" });
    expect(calls).toEqual(["layouts/status.json", { summary: "x" }]);
  });

  it("still reaches a dial, without a layout, and never a key", async () => {
    const dial = action("dial");
    await sendLayout(dial.a, "layouts/status.json");
    await sendFeedback(dial.a, { value: 1 });
    expect(dial.calls).toEqual([{ value: 1 }]);
    const key = action("key");
    await sendFeedback(key.a, { value: 1 });
    expect(key.calls).toEqual([]);
  });
});

describe("a dial's value", () => {
  const sizeOf = async (value: string) => {
    const dial = action("dial");
    await sendFeedback(dial.a, { title: "Mic", value, indicator: 0 });
    return (dial.calls[0] as { value: { value: string; font: { size: number } } }).value;
  };

  it("draws a level at the layout's own size, and a word that is too long for it smaller, uncut", async () => {
    expect(await sizeOf("+3.0 dB")).toEqual({ value: "+3.0 dB", font: { size: 24, weight: 600 } });
    const word = await sizeOf("Not paired");
    expect(word.value).toBe("Not paired");
    expect(word.font.size).toBeLessThan(24);
    expect(word.font.size).toBeGreaterThanOrEqual(16);
  });

  it("fits every word a dial can show, in every language", () => {
    const dir = new URL("../src/locales/", import.meta.url);
    const shown = [
      "streamdeck.auth.notPaired", "streamdeck.auth.adminOnly", "streamdeck.auth.refused", "streamdeck.auth.unreachable",
      "streamdeck.meter.noFeed", "streamdeck.mute.unavailable", "streamdeck.mute.noTrack", "streamdeck.gain.matrix", "streamdeck.state.notSetUp", "streamdeck.state.missing",
    ];
    const cut: string[] = [];
    for (const file of readdirSync(dir).filter((f) => f.endsWith(".json"))) {
      const words = JSON.parse(readFileSync(new URL(file, dir), "utf8")) as Record<string, string>;
      for (const key of shown) {
        expect(words[key], `${file} ${key}`).toBeTruthy();
        if (emsOf(words[key]!) * valueSize(words[key]!) > 108) cut.push(`${file} ${words[key]}`);
      }
    }
    expect(cut).toEqual([]);
  });

  it("says a dial needs an admin token at a readable size, in every language", () => {
    const dir = new URL("../src/locales/", import.meta.url);
    for (const file of readdirSync(dir).filter((f) => f.endsWith(".json"))) {
      const words = JSON.parse(readFileSync(new URL(file, dir), "utf8")) as Record<string, string>;
      expect(valueSize(words["streamdeck.auth.adminOnly"]!), file).toBeGreaterThanOrEqual(14);
    }
  });
});

describe("a dial's picture in the app", () => {
  const plugin = new URL("../com.polyemesis.streamdeck.sdPlugin/", import.meta.url);
  const sent = async (dial: boolean) => {
    const images: string[] = [];
    const a = { isDial: () => dial, setImage: async (i: string) => void images.push(i) };
    await sendDialIcon(a, "imgs/actions/viewers", plugin);
    return images;
  };

  it("is the plain glyph for Viewers, and a Viewers key keeps its own face", async () => {
    const glyph = readFileSync(new URL("imgs/actions/viewers@2x.png", plugin)).toString("base64");
    expect(await sent(true)).toEqual([`data:image/png;base64,${glyph}`]);
    expect(await sent(false)).toEqual([]);
  });
});
