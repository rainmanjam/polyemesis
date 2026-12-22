// Which actions take a layout and its values. A dial's touch strip and the Stream Deck Neo's Infobar
// both draw layouts; a key draws neither. Kept out of plugin.ts so the branch can be tested.

interface FeedbackAction {
  isDial(): boolean;
  isNeoInfobar(): boolean;
}

export async function sendFeedback(a: FeedbackAction, payload: Record<string, unknown>): Promise<void> {
  if (a.isDial() || a.isNeoInfobar()) {
    await (a as unknown as { setFeedback(p: Record<string, unknown>): Promise<void> }).setFeedback(payload);
  }
}

/** Only the Infobar's layout is set from code: a dial's is named in the manifest. */
export async function sendLayout(a: FeedbackAction, path: string): Promise<void> {
  if (a.isNeoInfobar()) {
    await (a as unknown as { setFeedbackLayout(p: string): Promise<void> }).setFeedbackLayout(path);
  }
}
