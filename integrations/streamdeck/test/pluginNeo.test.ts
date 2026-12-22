import { describe, expect, it } from "vitest";
import { sendFeedback, sendLayout } from "../src/feedback.js";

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
