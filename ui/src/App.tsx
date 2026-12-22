import { createContext, lazy, useCallback, useContext, useEffect, useState } from "react";
import { createBrowserRouter, Navigate, Route, Routes, useRouteError } from "react-router";
import { RouterProvider } from "react-router/dom";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Toaster, toast } from "sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { LiveDataProvider } from "@/components/LiveDataProvider";
import { LazyBoundary } from "@/components/ErrorBoundary";
import { api, ApiError } from "@/lib/api";
import { onSessionEnded } from "@/lib/session";
import { overlayLocation } from "@/lib/overlay";
import { setDisplayTimeZone } from "@/lib/format";
import { useT } from "@/lib/i18n";
import { ThemeProvider, useTheme } from "@/components/ThemeProvider";
import { AppLayout } from "@/components/AppLayout";
import { AuthScreen } from "@/pages/AuthScreen";
import { AutomationPage } from "@/pages/AutomationPage";
import { ClipsPage } from "@/pages/ClipsPage";
import { LibraryPage } from "@/pages/LibraryPage";
import { Dashboard } from "@/pages/Dashboard";
import { SourcesPage } from "@/pages/SourcesPage";
import { MetersPage } from "@/pages/MetersPage";
import { RoutingPage } from "@/pages/RoutingPage";
import { RenditionsPage } from "@/pages/RenditionsPage";
import { RecordingsPage } from "@/pages/RecordingsPage";
import { SettingsPage } from "@/pages/SettingsPage";
import { SystemPage } from "@/pages/SystemPage";
import { Loader2 } from "lucide-react";

// Monitoring is the only page that pulls in recharts — several hundred
// kilobytes nobody watching the dashboard has asked for. Split it out so the
// first paint pays for the pages it actually shows.
const MonitoringPage = lazy(() =>
  import("@/pages/MonitoringPage").then((m) => ({ default: m.MonitoringPage })),
);

const PlayoutPage = lazy(() =>
  import("@/pages/PlayoutPage").then((m) => ({ default: m.PlayoutPage })),
);

// The clip editor is reached from a recording in the library, never from the
// nav, and it carries a canvas timeline and a whole transcript nobody browsing
// the dashboard has asked to download. Split for the same reason Monitoring is.
//
// /clips/:id is the editor for one recording; /clips with no id is the live
// ring buffer, which is a different feature entirely. They share a path prefix
// and nothing else — see internal/api/clips.go.
const ClipEditor = lazy(() =>
  import("@/pages/ClipEditor").then((m) => ({ default: m.ClipEditor })),
);

// The public player is split for a different reason than Monitoring is: not to
// save the admin a download, but to save a VIEWER one. Somebody following a
// shared link is not signing in and has no use for the console, so /watch is
// resolved before the auth gate and pulls its own chunk.
// The jobs page carries the whole resource-policy editor and is opened when
// something needs explaining, not on every visit. Split for the same reason
// Monitoring is.
const JobsPage = lazy(() =>
  import("@/pages/JobsPage").then((m) => ({ default: m.JobsPage })),
);

// Chat opens its own socket and buffers messages for as long as it is mounted,
// so it is split for a reason the other lazy routes are not: a session that
// never opens the pane should not pay for it at all.
const ChatPage = lazy(() =>
  import("@/pages/ChatPage").then((m) => ({ default: m.ChatPage })),
);

const PublicPlayer = lazy(() =>
  import("@/pages/PublicPlayer").then((m) => ({ default: m.PublicPlayer })),
);

const OverlayPage = lazy(() =>
  import("@/pages/OverlayPage").then((m) => ({ default: m.OverlayPage })),
);

/** Whether this page load is the chat overlay or its dock (/overlay,
 *  /overlay/dock, or either with the key in the path): an OBS browser source
 *  with no session, decided before the gate for the same reason as the player.
 *  The same parser the page reads its key with, so the two cannot disagree. */
function isOverlayRoute(): boolean {
  return overlayLocation(window.location.pathname, window.location.hash) !== null;
}

/** Whether this page load is the public player.
 *
 *  Read from the raw location rather than from a route, because the decision has
 *  to be made before the router exists — the auth gate below runs first,
 *  and a viewer has no session for it to resolve. */
function isWatchRoute(): boolean {
  const p = window.location.pathname;
  return p === "/watch" || p.startsWith("/watch/");
}

/** Placeholder for a chunk still in flight. Same weight as the app's own
 *  loading states, so a split route reads as "loading", not as a flash. */
function RouteFallback() {
  return (
    <div className="flex h-64 items-center justify-center">
      <Loader2 className="h-4 w-4 animate-spin text-muted-foreground" />
    </div>
  );
}

/** The install's display zone, read once as the console starts and BEFORE any
 *  page draws, so every clock is in it on the first paint -- including on a
 *  cold load onto a page that never reads settings itself. api.getSettings
 *  sets it. A read that fails resets it to UTC, the default, rather than
 *  leaving the previous session's zone on the screen after a re-login; it must
 *  not keep the console from opening. */
async function loadDisplayZone(): Promise<void> {
  try {
    await api.getSettings();
  } catch {
    setDisplayTimeZone("UTC");
  }
}

type Session = { username: string; onSignOut: () => void };

const ConsoleSession = createContext<Session | null>(null);

/** A render error inside the router goes on to AppBoundary, as it did before,
 *  rather than to the router's own error screen. */
function RethrowRouteError(): never {
  throw useRouteError();
}

/* A data router, because useBlocker (the unsaved-changes prompt) needs one. It
 * holds a single catch-all so the <Routes> below stay as they were. Made once,
 * on first use: it listens to the browser's history for the life of the page. */
let consoleRouter: ReturnType<typeof createBrowserRouter> | undefined;
const getConsoleRouter = () =>
  (consoleRouter ??= createBrowserRouter([
    { path: "*", element: <ConsoleShell />, errorElement: <RethrowRouteError /> },
  ]));

function ConsoleRouter({ username, onSignOut }: Readonly<Session>) {
  const router = getConsoleRouter();
  return (
    <ConsoleSession.Provider value={{ username, onSignOut }}>
      <RouterProvider router={router} />
    </ConsoleSession.Provider>
  );
}

function ConsoleShell() {
  const { username, onSignOut } = useContext(ConsoleSession)!;
  const { theme } = useTheme();
  return (
    <>
      <TooltipProvider delayDuration={300}>
        {/* The live data socket is opened once, at the top, and shared by every
            page. Opening one per page would mean N sockets and N status feeds. */}
        <UnsavedChangesGuard />
        <LiveDataProvider>
          <Routes>
            <Route element={<AppLayout username={username} onSignOut={onSignOut} />}>
              <Route path="/" element={<Dashboard />} />
              <Route path="/sources" element={<SourcesPage />} />
              <Route path="/meters" element={<MetersPage />} />
              <Route path="/routing" element={<RoutingPage />} />
              <Route path="/routing/:id" element={<RoutingPage />} />
              <Route path="/renditions" element={<RenditionsPage />} />
              <Route
                path="/playout"
                element={
                  <LazyBoundary fallback={<RouteFallback />}>
                    <PlayoutPage />
                  </LazyBoundary>
                }
              />
              <Route path="/library" element={<LibraryPage />} />
              <Route path="/recordings" element={<RecordingsPage />} />
              <Route path="/clips" element={<ClipsPage />} />
              {/* The clip editor is per-recording and reached from the
                  library, never from the nav. */}
              <Route
                path="/clips/:id"
                element={
                  <LazyBoundary fallback={<RouteFallback />}>
                    <ClipEditor />
                  </LazyBoundary>
                }
              />
              <Route
                path="/jobs"
                element={
                  <LazyBoundary fallback={<RouteFallback />}>
                    <JobsPage />
                  </LazyBoundary>
                }
              />
              <Route
                path="/chat"
                element={
                  <LazyBoundary fallback={<RouteFallback />}>
                    <ChatPage />
                  </LazyBoundary>
                }
              />
              <Route path="/automation" element={<AutomationPage />} />
              <Route
                path="/monitoring"
                element={
                  <LazyBoundary fallback={<RouteFallback />}>
                    <MonitoringPage />
                  </LazyBoundary>
                }
              />
              <Route path="/settings" element={<SettingsPage />} />
              <Route path="/system" element={<SystemPage />} />
              <Route path="*" element={<Navigate to="/" replace />} />
            </Route>
          </Routes>
        </LiveDataProvider>
        <Toaster theme={theme} position="bottom-right" richColors closeButton />
      </TooltipProvider>
    </>
  );
}

type Gate =
  | { phase: "loading" }
  | { phase: "setup" }
  | { phase: "login" }
  | { phase: "ready"; username: string };

function AppRoutes() {
  const [gate, setGate] = useState<Gate>({ phase: "loading" });
  // Fixed for the life of the page: a viewer never navigates out of /watch, and
  // an admin never navigates into it without a full reload.
  const [watching] = useState(isWatchRoute);
  const [overlaid] = useState(isOverlayRoute);

  const resolveGate = useCallback(async () => {
    if (watching || overlaid) return;
    try {
      const { needsSetup } = await api.setupStatus();
      if (needsSetup) {
        setGate({ phase: "setup" });
        return;
      }
      const me = await api.me();
      await loadDisplayZone();
      setGate({ phase: "ready", username: me.username });
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        setGate({ phase: "login" });
        return;
      }
      // Anything else (server restarting, network blip) is treated as
      // "show the login screen" rather than a dead white page.
      setGate({ phase: "login" });
    }
  }, [watching, overlaid]);

  useEffect(() => {
    void resolveGate();
  }, [resolveGate]);

  // A 401 on any request once signed in means the session is gone -- expired,
  // revoked by a password change elsewhere, or the server's key rotated. Back
  // to the login screen rather than a console whose every button now fails
  // with the same toast. lib/session.ts decides which 401s count.
  const t = useT();
  // The toasts are the one third-party surface that takes a theme as a prop
  // rather than reading our tokens.
  const { theme } = useTheme();
  const signedIn = gate.phase === "ready";
  useEffect(() => {
    if (!signedIn) return;
    return onSessionEnded(() => {
      setGate({ phase: "login" });
      // One id, so a page firing six polls at once raises one toast, not six.
      toast.error(t("auth.sessionEnded"), { id: "session-ended" });
    });
  }, [signedIn, t]);

  const signOut = useCallback(async () => {
    try {
      await api.logout();
    } finally {
      setGate({ phase: "login" });
    }
  }, []);

  // Ahead of every gate: no session, no setup check, no toaster, no live-data
  // socket. A viewer following a shared link gets the player and nothing else.
  // The chat overlay: before every gate, like the player, and with no fallback
  // spinner -- anything drawn here is drawn on stream.
  if (overlaid) {
    return (
      <LazyBoundary fallback={null}>
        <OverlayPage />
      </LazyBoundary>
    );
  }

  if (watching) {
    return (
      <LazyBoundary fallback={<RouteFallback />}>
        <PublicPlayer />
      </LazyBoundary>
    );
  }

  if (gate.phase === "loading") {
    return (
      <div className="flex h-dvh items-center justify-center bg-surface">
        <Loader2 className="h-5 w-5 animate-spin text-muted-foreground" />
      </div>
    );
  }

  if (gate.phase === "setup" || gate.phase === "login") {
    return (
      <>
        <AuthScreen mode={gate.phase} onDone={resolveGate} />
        <Toaster theme={theme} position="bottom-right" richColors closeButton />
      </>
    );
  }

  return <ConsoleRouter username={gate.username} onSignOut={signOut} />;
}

/** The console. The theme provider sits above everything, including the
 *  sign-in screen (which is themed too); it is inert on /watch and the overlay
 *  pages, which never are. */
export default function App() {
  return (
    <ThemeProvider>
      <AppRoutes />
    </ThemeProvider>
  );
}
