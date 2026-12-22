// @vitest-environment jsdom

import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { AppBoundary } from "@/components/ErrorBoundary";
import en from "@/lib/i18n/en.json";

/* The whole console, signed in, on its real router. The unsaved-changes prompt
 * needs a data router; this pins that the app has one and that pages still
 * route under it. Every request but the sign-in ones is left unanswered. */

// One page that throws, to see where a render error ends up.
vi.mock("@/pages/RenditionsPage", () => ({
  RenditionsPage: () => {
    throw new Error("broken page");
  },
}));

vi.mock("@/lib/api", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api")>("@/lib/api");
  return {
    ...actual,
    api: {
      ...actual.api,
      setupStatus: () => Promise.resolve({ needsSetup: false }),
      me: () => Promise.resolve({ username: "owner" }),
      getSettings: () => Promise.resolve({}),
    },
  };
});

beforeAll(() => {
  vi.stubGlobal("fetch", () => new Promise(() => {}));
  vi.stubGlobal(
    "WebSocket",
    class {
      close() {}
    },
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  window.history.pushState({}, "", "/system");
});
afterAll(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// Importing the whole console is slow on a loaded machine.
const SLOW = { timeout: 15000 };

describe("the console's router", () => {
  it("serves the page in the address and follows a nav link", async () => {
    const { default: App } = await import("./App");
    render(<App />);
    const link = await waitFor(() => {
      const a = document.querySelector('a[href="/recordings"]');
      expect(a).toBeTruthy();
      return a as HTMLAnchorElement;
    }, SLOW);
    expect(window.location.pathname).toBe("/system");
    await act(async () => fireEvent.click(link));
    await waitFor(() => expect(window.location.pathname).toBe("/recordings"), SLOW);
    expect(screen.queryByText(/Unexpected Application Error/)).toBeNull();
    expect(document.querySelector('a[href="/recordings"][aria-current="page"]')).toBeTruthy();
  }, 30000);

  it("sends a page's render error to the app's crash notice", async () => {
    cleanup();
    vi.spyOn(console, "error").mockImplementation(() => {});
    const { default: App } = await import("./App");
    render(
      <AppBoundary>
        <App />
      </AppBoundary>,
    );
    const link = await waitFor(() => {
      const a = document.querySelector('a[href="/renditions"]');
      expect(a).toBeTruthy();
      return a as HTMLAnchorElement;
    }, SLOW);
    await act(async () => fireEvent.click(link));
    await waitFor(() => expect(screen.getByText(en["app.crashTitle"])).toBeTruthy(), SLOW);
    expect(screen.queryByText(/Unexpected Application Error/)).toBeNull();
  }, 30000);
});
