import { invalidateRoles } from "@/lib/viewerRoles";
import { chatExportUrl, type ChatExportFormat } from "@/lib/chatExport";
import { WIRE } from "@/lib/contract/wire";
import { setDisplayTimeZone } from "@/lib/format";
import { noteResponseStatus } from "@/lib/session";
import type { SaveApplied } from "@/lib/saveImpact";
import type {
  BroadcastWindowRow,
  MetaJob,
  MetaPushRequest,
  MetaTarget,
} from "@/lib/metadataPush";
import type {
  CaptionExportFormat,
  CaptionExportSource,
  RenditionConcern,
  ActivityFeedResponse,
  ActivityKind,
  ActivitySourcesResponse,
  ActivityTestRequest,
  ActivityTestResponse,
  AccountStats,
  AnalyticsLive,
  AnalyticsReport,
  AnalyticsStream,
  AcmePreflight,
  ApiToken,
  TokenScope,
  McpAccess,
  McpLevel,
  ObsConfig,
  ObsResponse,
  AutomodExplainRequest,
  AutomodExplanation,
  AutomodMatrixView,
  AutomodModelStats,
  AutomodSlot,
  AutomodTestRequest,
  AutomodTestResult,
  BitrateSample,
  BroadcastEnd,
  StudioEventView,
  YouTubeEventRow,
  YouTubeStreamRow,
  YouTubeVerticalView,
  BulkDestReport,
  DelayDumpResult,
  KeyTestResult,
  ChatModerationResult,
  ChatModerator,
  ChatOverview,
  ChatPlatform,
  ChatSearchResult,
  ChatLiveView,
  ChatSendResponse,
  ChatSendTarget,
  ChatMute,
  XChatModerator,
  ChatSettings,
  ChatUserCard,
  ViewerNote,
  ViewerTagList,
  ChatFlagsResult,
  CredentialCheck,
  Destination,
  DestinationId,
  DeviceAuth,
  DevicePoll,
  DiskUsage,
  DryRunResult,
  EncoderList,
  ExpertArgs,
  ExpertResponse,
  FailoverPin,
  FailoverStatus,
  FontInfo,
  JobKindInfo,
  JobsOverview,
  JobState,
  JobStats,
  JobView,
  Levels,
  LibraryRecording,
  LibrarySession,
  LibraryView,
  LogLine,
  MediaFile,
  Metadata,
  Platform,
  PlatformAccount,
  PlatformCreds,
  PlayoutAdminView,
  PlayoutProtection,
  PlayoutPublicView,
  BeaconV1,
  PlayoutUrls,
  PlaylistStatus,
  PostProdSettings,
  Preset,
  PresetOpts,
  ProcessInfo,
  Recording,
  Rendition,
  RenditionBounds,
  RenditionDeleted,
  RenditionPreset,
  PlatformPresetInfo,
  ServiceInfo,
  RenditionView,
  RoutingProfile,
  RoutingResult,
  SearchParams,
  SearchResults,
  Settings,
  SetupGuide,
  Source,
  SourceId,
  SourceInfo,
  SourceView,
  Status,
  StreamHealthView,
  DebugState,
  SystemInfo,
  SettingsVersion,
  SystemStats,
  TlsStatus,
  TourState,
  TrackAnnotation,
  TranscriptTrack,
  TranscriptView,
  Hook,
  HookMeta,
  HookDelivery,
  HookTestResult,
  HookCreated,
  HookTrigger,
  StorageTarget,
  StorageTargetBody,
  StorageTargetList,
  StorageTestResult,
  VersionInfo,
  UpgradePlan,
  UpgradeResult,
  TimelineRow,
  RecordingJobKind,
} from "./types";
import type { ChatOverlay, OverlayInput, OverlaysResponse } from "./overlay";
import type { Poll, PollSpec, PollsResponse } from "./polls";
import type { Publication, PublishForm, PublishPrepared, PublishTargets } from "./publish";

const BASE = "/api/v1";

/** One destination a refusal is ABOUT, exactly as the server named it.
 *
 *  Mirrors `accountDestination` in internal/api/oauth_handlers.go. It rides on
 *  the 409 that refuses an unconfirmed disconnect AND on the 200 that reports a
 *  confirmed one, for the reason the Go side gives: an operator who confirmed
 *  still has to know what they just did, and a client that only ever sees a
 *  count cannot render a sentence with a destination's name in it. */
export interface AccountDestination {
  id: number;
  name: string;
  platform: Platform;
  /** The operator's run/stop intent. It survives the disconnect — the FK is
   *  ON DELETE SET NULL and nothing clears this — so an enabled row goes on
   *  being reconciled with no account behind it. */
  enabled: boolean;
  broadcastId?: string;
  phase?: string;
  /** There is a broadcast and the platform has not said it is over. */
  broadcasting: boolean;
}

/** What a disconnect answers with once it goes through. */
export interface AccountDeleted {
  status: string;
  destinations?: AccountDestination[];
  warnings?: string[];
}

/** Thrown for any non-2xx response, carrying the server's message. */
export class ApiError extends Error {
  // Written out longhand rather than as a parameter property: the build sets
  // erasableSyntaxOnly, which forbids TS syntax that emits runtime code.
  readonly status: number;
  /** The server's machine-readable reason, `""` when it sent none.
   *
   *  It exists so that a caller distinguishing one refusal from another does
   *  not have to match on `message`. `"no_source"` is the first: a 503 saying
   *  this install has no programme yet is an empty state, and every other 503
   *  is a fault -- telling them apart by reading the English would break on a
   *  reword and could never work once that sentence is translated. */
  readonly code: string;

  /** The rows the refusal is about, `[]` when the server named none.
   *
   *  LIFTED HERE RATHER THAN AT THE CALL SITE, for the same reason `code` is.
   *  A refusal that names rows is useless to an operator unless the screen can
   *  print the names, and the only place the body still exists is inside
   *  `request`. A caller that had to re-parse the response would first need the
   *  response, which the throw has already thrown away.
   *
   *  Only `account_in_use` sends this today. `[]` is therefore the ordinary
   *  value and a caller reading it on any other error gets an empty list rather
   *  than `undefined` — a `.map` over a refusal is not allowed to be the thing
   *  that breaks the error path. */
  readonly destinations: AccountDestination[];

  /** The settings version the server STORED before refusing, `""` when it
   *  stored nothing.
   *
   *  Only PUT /settings sends this, on the errors that come after its store
   *  -- a refused ingest on an install with no source, a failed reconcile.
   *  Lifted here for the reason `destinations` is: the body is gone by the
   *  time a caller sees the throw. putSettings is its one reader. */
  readonly storedVersion: string;

  constructor(
    status: number,
    message: string,
    code = "",
    destinations: AccountDestination[] = [],
    storedVersion = "",
  ) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.destinations = destinations;
    this.storedVersion = storedVersion;
  }
}

/** The code the server sends when this install has no source yet.
 *
 *  Written once, here, next to the field it reads. Every screen that draws an
 *  empty state compares against it, and a string literal repeated across four
 *  pages is four chances to typo it into a comparison that is simply always
 *  false -- which fails by drawing the red toast, i.e. by looking exactly like
 *  the bug it was supposed to fix. lib/no-source-code.test.ts reads the Go
 *  constant and asserts this equals it. */
export const NO_SOURCE = "no_source";

/** Whether a rejected request failed because the install has no programme yet.
 *
 *  This is an EMPTY STATE, not a fault: nothing is broken, and the only thing
 *  missing is a source only the operator can create. A caller that treats it
 *  like any other error tells a first-time operator that their brand-new
 *  install is failing. */
export function isNoSource(e: unknown): boolean {
  return e instanceof ApiError && e.code === NO_SOURCE;
}

/** The code a settings save is refused with when the stored document changed
 *  after the page read it. Mirrors codeSettingsConflict in internal/api/api.go;
 *  lib/settings-version.test.ts holds the two together. */
export const SETTINGS_CONFLICT = "settings_conflict";

/** Whether a settings save was refused because somebody else saved first.
 *
 *  Not a fault and not retryable: the same save sent again conflicts again,
 *  because the page is still holding the old document. The answer is a reload,
 *  and a screen that treats this like any other error offers a retry that
 *  cannot work. */
export function isSettingsConflict(e: unknown): boolean {
  return e instanceof ApiError && e.code === SETTINGS_CONFLICT;
}

/** The code the server sends when a disconnect would cut destinations loose.
 *
 *  Written here beside NO_SOURCE and for the same reason: a screen branches on
 *  this rather than on the English, because the English is due to be translated
 *  into fifteen languages and a comparison against a sentence is a comparison
 *  that will one day be false everywhere but en-GB.
 *
 *  THIS IS THE ORDINARY ANSWER, not an edge case. `accountDestination.blocks()`
 *  fires on `Enabled` alone and a normal install leaves its destinations
 *  enabled, so most disconnects get this back the first time. A client with no
 *  branch for it is a client whose Disconnect button does nothing.
 *
 *  lib/account-in-use-code.test.ts reads the Go constant and asserts this
 *  equals it. */
export const ACCOUNT_IN_USE = "account_in_use";

/** Whether a rejected request was the disconnect refusal.
 *
 *  A type guard rather than a boolean, so a caller that has narrowed on it can
 *  reach `e.destinations` and `e.message` without a second cast — the two
 *  things it needs in order to say WHICH destinations are in the way. */
export function isAccountInUse(e: unknown): e is ApiError {
  return e instanceof ApiError && e.code === ACCOUNT_IN_USE;
}

/** The cookie the server sets for the double-submit CSRF check, and the header
 *  that must echo it (auth.CSRFCookie, auth.CSRFHeader, via the wire contract). */
const CSRF_COOKIE = WIRE.auth.csrfCookie;
const CSRF_HEADER = WIRE.auth.csrfHeader;

/** Read the double-submit CSRF token the server set as a readable cookie. */
function csrfToken(): string {
  const match = new RegExp(String.raw`(?:^|;\s*)${CSRF_COOKIE}=([^;]+)`).exec(document.cookie);
  return match ? decodeURIComponent(match[1]) : "";
}

/** Send one request to the API with the session's credentials, the CSRF header
 *  on every non-GET, and the session-ended check, and hand back the raw
 *  Response. This is the ONLY place that decorates a request; `request` parses
 *  JSON on top of it, and the callers that need the body untouched (an image
 *  upload, a file download) use it directly. A `Content-Type` already on
 *  `init.headers` is kept. */
export async function requestRaw(path: string, init: RequestInit = {}): Promise<Response> {
  const method = (init.method ?? "GET").toUpperCase();
  const headers = new Headers(init.headers);
  // Only a string body is JSON; a FormData or Blob body brings its own type.
  if (typeof init.body === "string" && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");
  if (method !== "GET" && method !== "HEAD") headers.set(CSRF_HEADER, csrfToken());

  const resp = await fetch(BASE + path, { ...init, headers, credentials: "same-origin" });
  // A 401 mid-session returns the console to the login screen; see
  // lib/session.ts for which 401s do not.
  noteResponseStatus(path, resp.status);
  return resp;
}

/** The body of a response, parsed as JSON when it is, else as the raw text. */
async function readBody(resp: Response): Promise<unknown> {
  const text = await resp.text();
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch {
    return text;
  }
}

/** The ApiError for a non-ok response whose body is already read. `fallback`
 *  is the sentence when the body has none. */
function apiErrorFrom(status: number, body: unknown, fallback = `request failed (${status})`): ApiError {
  let msg = fallback;
  if (body && typeof body === "object" && "error" in body) msg = String((body as { error: unknown }).error);
  else if (typeof body === "string" && body && !looksLikeHtml(body)) msg = body;
  // Omitted by the server on every error that has nothing to branch on, so
  // absent is the common case and "" is the honest reading of it.
  const code =
    body && typeof body === "object" && "code" in body
      ? String((body as { code: unknown }).code)
      : "";
  const storedVersion =
    body && typeof body === "object" && "version" in body
      ? String((body as { version: unknown }).version)
      : "";
  return new ApiError(status, msg, code, refusedDestinations(body), storedVersion);
}

/** The ApiError for a non-ok response nobody has read yet. */
export async function apiErrorFromResponse(resp: Response, fallback?: string): Promise<ApiError> {
  return apiErrorFrom(resp.status, await readBody(resp), fallback);
}

/** JSON in, JSON out, and the ApiError (with `code`, the refused destinations
 *  and a settings-conflict `storedVersion`) on failure. */
export async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const resp = await requestRaw(path, init);
  if (resp.status === 204) return undefined as T;
  const body = await readBody(resp);
  if (!resp.ok) throw apiErrorFrom(resp.status, body);
  reportReconcileFailure(body);
  return body as T;
}

/** Whether an error body is an HTML page rather than a sentence.
 *
 *  The server answers errors in JSON, and a few routes in plain text through
 *  http.Error. An HTML body came from something in between -- a reverse proxy's
 *  502 page while the server restarts, a captive portal -- and quoting it
 *  whole would put a page of markup in a toast. The status says more. */
function looksLikeHtml(text: string): boolean {
  return /^\s*</.test(text);
}

/** The `destinations` array off an error body, `[]` when there is none.
 *
 *  Defensive about the ELEMENTS as well as the field, because this runs on the
 *  error path: a body whose `destinations` is a string, or an object, must
 *  produce an empty list rather than something a `.map` will throw inside. The
 *  rows themselves are trusted once the array is — they come from this
 *  install's own server, and a screen that re-validated every field would be
 *  writing a second copy of the Go struct. */
function refusedDestinations(body: unknown): AccountDestination[] {
  if (!body || typeof body !== "object" || !("destinations" in body)) return [];
  const list = (body as { destinations: unknown }).destinations;
  return Array.isArray(list) ? (list as AccountDestination[]) : [];
}

/** Raise the amber toast for a mutation the server saved but could not apply.
 *
 *  #709. Sixteen handlers used to log a failed reconcile and answer 200, so the
 *  dashboard raised a green toast for a change that had not taken effect —
 *  worst of all on a destination delete, where the row left the list while the
 *  FFmpeg child kept publishing. The server now says `reconcileFailed: true`
 *  and puts the sentence in `warnings`.
 *
 *  IN THE TRANSPORT, NOT AT THE CALL SITES, and that is the point. The
 *  alternative is fifteen call sites each deciding whether to read the flag,
 *  which is the same per-site choice the server change removed — and the next
 *  mutation added would get whichever one its neighbour happened to be. Here it
 *  is one decision, and a route added tomorrow is covered without being told.
 *
 *  A DestinationDialog-style caller that already renders `warnings` itself
 *  keeps doing so; the flag is what this reads, so a warning the server
 *  attached for another reason is not doubled. */
function reportReconcileFailure(body: unknown): void {
  if (!body || typeof body !== "object") return;
  const b = body as { reconcileFailed?: unknown; warnings?: unknown };
  if (b.reconcileFailed !== true) return;
  const lines = Array.isArray(b.warnings) ? b.warnings.filter((w) => typeof w === "string") : [];
  const msg =
    lines.length > 0
      ? (lines.at(-1) as string)
      : "The change was saved but the running pipeline could not be updated to match it.";
  // Long, because this one is not a status update: nothing retries the
  // reconcile, so an operator who misses it is looking at a console that
  // disagrees with the processes until the next successful save or a restart.
  void import("sonner").then(({ toast }) => toast.warning(msg, { duration: 15000 }));
}

/** The warnings a mutation's own handler attached -- what a delete could not
 *  take with it, say -- WITHOUT the reconcile sentence, which
 *  reportReconcileFailure has already raised. The server appends that one
 *  last, so it is dropped from the end when the flag says it is there. */
export function mutationWarnings(body: unknown): string[] {
  if (!body || typeof body !== "object") return [];
  const b = body as { reconcileFailed?: unknown; warnings?: unknown };
  const list = Array.isArray(b.warnings) ? b.warnings.filter((w): w is string => typeof w === "string") : [];
  return b.reconcileFailed === true ? list.slice(0, -1) : list;
}

/** The query string of one Twitch channel tool call; see api.twitchTool. The
 *  path itself stays a template literal at each call so the console contract
 *  test can see which server route it reaches. */
function twitchToolQuery(account: string | undefined, params: Record<string, string> = {}) {
  const q = new URLSearchParams(params);
  if (account) q.set("account", account);
  const qs = q.toString();
  return qs ? `?${qs}` : "";
}

const get = <T,>(p: string) => request<T>(p);
const post = <T,>(p: string, body?: unknown) =>
  request<T>(p, { method: "POST", body: body ? JSON.stringify(body) : undefined });
const put = <T,>(p: string, body: unknown) =>
  request<T>(p, { method: "PUT", body: JSON.stringify(body) });
// PATCH is not PUT with a different name here: the one caller sends a partial
// body where an omitted field means "leave it alone", and sending that to a PUT
// endpoint would ask the server to treat absent as empty.
const patch = <T,>(p: string, body: unknown) =>
  request<T>(p, { method: "PATCH", body: JSON.stringify(body) });
const del = <T,>(p: string) => request<T>(p, { method: "DELETE" });
// DELETE WITH A BODY, and a second verb rather than an optional argument on
// `del`. Thirty-odd routes are deleted through `del` and only the confirmed
// ones -- a platform disconnect, a source, a destination -- take a body; an
// optional parameter would let every one of the others acquire one by a typo,
// and — worse in the other direction — would let a route that MUST send
// `{"confirm": true}` be called without it and look identical at the call site.
// Two names means the confirmed deletes are greppable and an unconfirmed one
// cannot be reached by forgetting an argument.
const delWithBody = <T,>(p: string, body: unknown) =>
  request<T>(p, { method: "DELETE", body: JSON.stringify(body) });

/** The generic verbs, for routes that have no named wrapper in `api` (lib/autoApi.ts). */
export const http = { get, post, put, del };

/** `?t=<token>` when a playback token is in play, empty otherwise. The public
 *  routes accept the token this way because an <img> src and a <video> src are
 *  the only handles a player page has on those requests. */
function tokenQuery(token?: string): string {
  return token ? `?t=${encodeURIComponent(token)}` : "";
}

/** `?source=<id>` — WHICH PROGRAMME a request is for.
 *
 *  Issue #497: a handful of routes resolved their engine through the server's
 *  DEFAULT one, which is the right answer only on an install with a single
 *  source. Editing a track label while looking at programme 2 therefore
 *  rewrote programme 1's ingest and restarted its live destinations, with no
 *  click and no confirmation — a 500 ms debounce fired it.
 *
 *  The server now refuses these routes without an id whenever the install runs
 *  more than one programme, so an omitted argument here fails loudly on the
 *  installs where it would have been wrong and changes nothing on the ones
 *  where it cannot be. Optional in the type for exactly that reason: a
 *  destination row written before sources existed carries no `sourceId`, and
 *  guessing one on its behalf is the bug this parameter exists to end. */
export function sourceQuery(sourceId?: number | null): string {
  return sourceId == null ? "" : `?source=${encodeURIComponent(String(sourceId))}`;
}

export interface DestinationWithRouting {
  destination: Destination;
  routing?: RoutingResult;
  routingError?: string;
}

/** Upload one file, reporting progress.
 *
 *  XMLHttpRequest rather than fetch, and not for nostalgia: fetch cannot report
 *  UPLOAD progress at all. Streams-based request bodies would allow it but are
 *  not available in Safari, and a multi-gigabyte upload with no progress bar is
 *  indistinguishable from a hung one.
 *
 *  Content-Type is deliberately NOT set. The browser must generate it, because
 *  only it knows the multipart boundary it just chose; setting it by hand
 *  produces a body the server cannot parse. */
export function uploadMedia(
  file: File,
  onProgress?: (fraction: number) => void,
  signal?: AbortSignal,
): Promise<MediaFile> {
  return new Promise<MediaFile>((resolve, reject) => {
    const form = new FormData();
    form.append("file", file, file.name);

    const xhr = new XMLHttpRequest();
    xhr.open("POST", BASE + "/media");
    xhr.withCredentials = true;
    xhr.setRequestHeader(CSRF_HEADER, csrfToken());

    xhr.upload.onprogress = (e) => {
      if (e.lengthComputable && onProgress) onProgress(e.loaded / e.total);
    };
    xhr.onload = () => {
      // The same session-ended check and error shape as requestRaw: an expired
      // session mid-upload returns the console to sign-in, and the server's
      // `code` survives.
      noteResponseStatus("/media", xhr.status);
      let body: unknown = xhr.responseText;
      try {
        body = JSON.parse(xhr.responseText);
      } catch {
        /* a non-JSON body is read as text */
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        resolve(body as MediaFile);
        return;
      }
      reject(apiErrorFrom(xhr.status, body, `upload failed (${xhr.status})`));
    };
    // A network failure and an abort are different things to a user: one is
    // "try again", the other is "you did that on purpose".
    xhr.onerror = () => reject(new ApiError(0, "the upload could not reach the server"));
    xhr.onabort = () => reject(new ApiError(0, "upload cancelled"));

    signal?.addEventListener("abort", () => xhr.abort(), { once: true });
    xhr.send(form);
  });
}

/** Settings versions that a save FROM THIS PAGE replaced even though it
 *  answered with an error: read-at version -> the version then stored.
 *
 *  PUT /settings stores the document before it can refuse the ingest half of
 *  it (no source yet) or fail to apply it (a reconcile), and says so by
 *  putting the stored version on the error. The page that saved is still
 *  holding the document it READ, whose version the server has now moved on
 *  from -- by this page's own hand. Sending that old version on the next save
 *  was refused as "changed by someone else", which is false.
 *
 *  Kept HERE rather than in each of the four pages that save settings, so
 *  none of them can forget: every save goes through putSettings. Only a
 *  version this client itself replaced is followed; a change made anywhere
 *  else moves the stored version past the one recorded, and still conflicts. */
const settingsVersionsReplacedHere = new Map<string, SettingsVersion>();

/** The one place settings set the console's display zone. */
function noteDisplayZone(s: Settings): Settings {
  setDisplayTimeZone(s.display?.timeZone);
  return s;
}

export const api = {
  // --- automod ---
  automodMatrix: () => get<AutomodMatrixView>("/automod/matrix"),
  automodStats: () => get<AutomodModelStats>("/automod/stats"),
  /** The protection test box: what the pack and the rules say about a pretend
   *  message. Offline and session-only; nothing is stored or sent anywhere. */
  automodExplain: (req: AutomodExplainRequest) =>
    post<AutomodExplanation>("/automod/explain", req),
  /** Sets or clears the model API key. Empty clears it. The key is never
   *  returned by any endpoint, so the UI can only ever report that one is set. */
  setAutomodKey: (key: string, checker?: AutomodSlot) =>
    put<{ hasApiKey: boolean }>(
      "/settings/automod-key",
      // The primary sends no `checker`, which is what every server reads as
      // the primary -- including one that predates there being two.
      checker === undefined || checker === "primary" ? { key } : { key, checker },
    ),
  /** Runs the Test button: three synthetic messages against the connection
   *  on screen, with the checker's sealed key. A pass is what lets the server
   *  accept that checker being switched on. */
  testAutomodChecker: (req: AutomodTestRequest) =>
    post<AutomodTestResult>("/automod/test", req),

  // --- media uploads ---
  /* Clip publishing (#5c). Every route is session-only server-side; the
     console is the only caller, and publishClip needs the confirmation that
     preparePublish minted for the same form. */
  publishTargets: (clipJobId: number) =>
    get<PublishTargets>(`/publish/targets?clip=${encodeURIComponent(String(clipJobId))}`),
  preparePublish: (form: PublishForm) => post<PublishPrepared>("/publish/prepare", form),
  publishClip: (form: PublishForm, confirmToken: string) =>
    post<Publication>("/publish", { ...form, confirmToken }),
  publication: (id: number) => get<Publication>(`/publish/${id}`),

  media: () => get<MediaFile[]>("/media"),
  deleteMedia: (name: string) => del<void>(`/media/${encodeURIComponent(name)}`),
  uploadMedia,
  /** Queues a re-inspection of a file already on the server (#202).
   *
   *  It returns as soon as the job is QUEUED, not when the file has been read:
   *  the inspection is an FFprobe against something that may be several
   *  gigabytes, on a box that is also encoding a broadcast, so it runs in the
   *  job queue under the resource policy. `created` is false when an identical
   *  re-check was already queued or running and this one folded into it.
   *
   *  The listing does not change on the way back. Callers refresh when the job
   *  finishes, not when this resolves. */
  verifyMedia: (name: string) =>
    post<{ job: JobView; created: boolean }>(
      `/media/${encodeURIComponent(name)}/verify`,
    ),

  // --- version ---
  /** The cached answer. Never triggers a network call to GitHub on its own. */
  version: () => get<VersionInfo>("/version"),
  /** Asks the server to consult the release feed. Rate-limited server-side by a
   *  6h TTL, so calling this on a click is safe. */
  checkUpdate: () => post<VersionInfo>("/version/check"),

  // --- upgrade ---
  /** What could be done about the available release, on this box. Ask on an
   *  operator's action, never on page load: building the answer creates a file
   *  in the install directory to find out whether it can be written to. */
  upgradePlan: () => get<UpgradePlan>("/upgrade/plan"),
  /** Download, verify and swap the binary. Does NOT restart anything.
   *
   *  `version` confirms the release the operator was looking at; it does not
   *  choose one. The server installs whatever its last check found and refuses
   *  if the two disagree, so a page left open overnight cannot install a
   *  release nobody read the notes for.
   *
   *  `force` overrides the on-air refusal. Only ever send it from an explicit
   *  confirmation that named what is live. */
  upgradeStage: (version: string, force = false) =>
    post<UpgradeResult>("/upgrade/stage", { version, force }),
  /** Put the previous binary back. Also does not restart anything. */
  upgradeRollback: (force = false) => post<UpgradeResult>("/upgrade/rollback", { force }),

  // --- setup & auth ---
  /** `sources` is how many programmes exist, and it is here rather than on a
   *  signed-in route because this is the only status a browser can read before
   *  it has an account. It is optional because the server omits it when the
   *  count cannot be read — absent means "unknown", which is not the same
   *  answer as 0 and must not be rendered as one. */
  setupStatus: () =>
    get<{ needsSetup: boolean; minPasswordChars: number; sources?: number }>("/setup"),
  /** GET /health, unauthenticated. Typed as the overall status ONLY: the
   *  response also carries per-check `detail` strings (database errors, file
   *  paths) that are for an operator's logs and probes, and leaving them out
   *  of the type keeps the sign-in screen from ever rendering one. A fatal
   *  check answers 503, which arrives as an ApiError. */
  health: () => get<{ status: string }>("/health"), // "ok" or "degraded"
  /** setupCode is the one-time code the server printed at startup and wrote
   *  to <data dir>/setup-code. Without it the server answers 403: an open port
   *  on a fresh install is not an invitation to become its admin. */
  setup: (username: string, password: string, setupCode: string) =>
    post<{ username: string }>("/setup", { username, password, setupCode }),
  login: (username: string, password: string) =>
    post<{ username: string }>("/auth/login", { username, password }),
  logout: () => post<{ status: string }>("/auth/logout"),
  me: () => get<{ username: string }>("/auth/me"),
  changePassword: (current: string, next: string) =>
    post<{ status: string }>("/auth/password", { current, new: next }),

  // --- api tokens ---
  listTokens: () => get<ApiToken[]>("/auth/tokens"),
  /**
   * `plaintext` is the only time the secret exists — nothing stores it, so a
   * caller that drops it has to mint a new token.
   */
  createToken: (name: string, scope: TokenScope) =>
    post<{ token: ApiToken; plaintext: string }>("/auth/tokens", { name, scope }),
  revokeToken: (id: number) => del<{ status: string }>(`/auth/tokens/${id}`),

  // --- AI assistant access (MCP) ---
  // Session-only on the server: no API token can read or change these.
  mcpAccess: () => get<McpAccess>("/mcp/access"),
  setMcpAccess: (enabled: boolean, levels?: McpLevel[]) =>
    put<McpAccess>("/mcp/access", levels ? { enabled, levels } : { enabled }),
  // --- chat polls (#14) ---
  /** The running poll (or null) and the history, newest first. */
  listPolls: (limit?: number) => get<PollsResponse>("/polls" + (limit ? `?limit=${limit}` : "")),
  startPoll: (spec: PollSpec) => post<Poll>("/polls", spec),
  /** Ends it early. The result may still say "closing" for a few seconds. */
  endPoll: (id: number) => post<Poll>(`/polls/${id}/end`),

  // --- chat overlays (session-only) ---
  listOverlays: () => get<OverlaysResponse>("/overlays"),
  createOverlay: (o: OverlayInput) => post<ChatOverlay>("/overlays", o),
  updateOverlay: (id: number, o: OverlayInput) => put<ChatOverlay>(`/overlays/${id}`, o),
  deleteOverlay: (id: number) => del<void>(`/overlays/${id}`),
  /** A new key; the old URL stops working and open overlays disconnect. */
  rotateOverlayKey: (id: number) => post<ChatOverlay>(`/overlays/${id}/key`),
  /** No key at all until rotated again. */
  revokeOverlayKey: (id: number) => del<ChatOverlay>(`/overlays/${id}/key`),

  // --- onboarding tour ---
  /** Whether the tour should still be offered. */
  tourState: () => get<TourState>("/tour"),
  /**
   * Records that the tour was finished or dismissed — the two write the same
   * thing, because the offer is one-time either way and Settings carries the
   * replay control for anyone who changes their mind.
   *
   * Idempotent on the server: the first completion wins, so calling it twice
   * (finishing the last step also destroys the popover, which is the dismiss
   * path) cannot move the timestamp or un-complete it.
   */
  completeTour: () => post<TourState>("/tour/complete"),

  // --- system & telemetry ---
  system: (sourceId?: number | null) => get<SystemInfo>("/system" + sourceQuery(sourceId)),
  /* REQUIRED, not optional, and that is the whole point.
   *
   * These four describe ONE programme. The server refuses them with
   * `source_required` when an install has two or more and the request names
   * none -- because answering the default is what let five separate bugs report
   * programme 1's figures on somebody else's screen.
   *
   * Optional here would move that refusal from compile time to a 400 at 4pm on
   * a Friday. Required means a caller that has not decided which programme it
   * is asking about does not build, and TypeScript names every site. `system`
   * stays optional: most of what it returns describes the machine, and the
   * setup wizard reads it before any source exists. */
  status: (sourceId: number | null) => get<Status>("/status" + sourceQuery(sourceId)),
  source: (sourceId: number | null) => get<SourceInfo>("/source" + sourceQuery(sourceId)),
  levels: (sourceId: number | null) =>
    get<{ levels: Levels; at: string; feed: "none" | "live" | "stale" }>("/levels" + sourceQuery(sourceId)),
  stats: () =>
    get<{ system: SystemStats; bitrate: BitrateSample[] | null }>("/stats"),

  // --- settings ---
  /* THE CLOCKS FOLLOW THE SETTINGS: every settings read and every save sets the
   * display zone, through the one function below, so a zone changed from
   * another browser or an API client shows up as soon as this console fetches
   * settings again. App also reads it once at start, before any page draws, so
   * the first paint does not depend on which page happens to read settings. */
  getSettings: async (): Promise<Settings> => {
    return noteDisplayZone(await get<Settings>("/settings"));
  },
  /** Saves the settings and returns THE SETTINGS, not the whole response.
   *
   *  PUT /settings answers with api.settingsResponse, which embeds db.Settings
   *  and adds a `reload` report describing what saving just did. This function
   *  used to be typed `put<Settings>` and hand that whole object back, so
   *  SettingsPage stored `reload` as part of its settings state and the NEXT
   *  save PUT it back into a decoder with DisallowUnknownFields -- 400,
   *  `unknown field "reload"`. A second save from one page load always failed.
   *
   *  tsc could never see it: the declared type said `Settings` while the wire
   *  carried more, so the assertion was simply untrue and nothing checks that.
   *  Stripping it HERE makes the declaration true, which is the only place it
   *  can be made true -- every caller downstream is entitled to believe it.
   *
   *  `reload` is discarded rather than surfaced because nothing reads it today.
   *  A caller that wants it should take it from a response type that says so.
   *
   *  `version` is NOT discarded, and must not be: it is what the next save
   *  from the same page is checked against. See Settings.version. */
  putSettings: async (s: Settings): Promise<Settings> => {
    // A version this client's OWN earlier save replaced, followed forward --
    // see settingsVersionsReplacedHere.
    const sent = s.version;
    const current = sent ? settingsVersionsReplacedHere.get(sent) : undefined;
    let result: Settings & { reload?: unknown };
    try {
      result = await put<Settings & { reload?: unknown }>(
        "/settings",
        current ? { ...s, version: current } : s,
      );
    } catch (err) {
      if (sent && err instanceof ApiError && err.storedVersion) {
        settingsVersionsReplacedHere.set(sent, err.storedVersion as SettingsVersion);
      }
      throw err;
    }
    const { reload: _reload, ...saved } = result;
    return noteDisplayZone(saved as Settings);
  },
  /** The MQTT broker password, on its own route.
   *
   *  Not a field on the settings blob: that blob travels outward on every
   *  settings read, and a write-only field inside a read-write payload is a
   *  trap -- a client that PUT back what it GOT would blank the password every
   *  time. An empty string CLEARS the stored password. */
  putMqttPassword: (password: string) =>
    put<{ hasPassword: boolean }>("/settings/mqtt-password", { password }),
  /** The OBS bridge (#16): configuration and live status. */
  getObs: () => get<ObsResponse>("/obs"),
  /** Replaces the whole bridge configuration; a field left out is off. */
  putObs: (cfg: ObsConfig) => put<ObsResponse>("/obs", cfg),
  /** The obs-websocket password, write-only, for the reason
   *  putMqttPassword is. An empty string clears it. */
  putObsPassword: (password: string) => put<{ hasPassword: boolean }>("/obs/password", { password }),
  /** Per-item readiness for the configured playlist -- whether the upload
   *  behind each entry still exists and has what the selector needs to play
   *  it. Separate from getSettings() because settings only carries what the
   *  operator TYPED; this reports what the server can actually DO with it. */
  playlistStatus: () => get<PlaylistStatus>("/failover/playlist"),
  /** Put one failover source on air by hand, or hand the choice back.
   *
   *  THE WAY OUT OF A ONE-WAY DOOR. `failover.return` defaults to `manual`,
   *  which means that once the tier has moved a broadcast to the backup, the
   *  slate or the playlist, nothing brings it back on its own -- and until this
   *  wrapper existed the route that brings it back (POST /failover/source, live
   *  since the tier shipped) had no caller anywhere in the console. An operator
   *  whose encoder dropped and recovered watched the standby feed go out with
   *  no control on any screen able to end it. #768.
   *
   *  "auto" CLEARS the pin rather than selecting anything; every other value is
   *  honoured only while that source is actually delivering, which is what
   *  makes a pin safe -- see engine.SwitchSource. A pin on a primary that is
   *  still down is therefore accepted and takes effect when it returns, so a
   *  200 here does NOT mean the picture has already changed. Read the answer,
   *  which is the tier's state after the decision.
   *
   *  `sourceId` is required in spirit and typed as it is for the reason
   *  listProcesses states: the handler resolves a scoped engine and refuses
   *  with 400 source_required on any install running more than one programme.
   *  A switch aimed at the wrong programme puts a DIFFERENT show on its slate
   *  while reporting success for the one the operator named (#497). */
  switchSource: (source: FailoverPin, sourceId: number | null) =>
    post<FailoverStatus>("/failover/source" + sourceQuery(sourceId), { source }),

  // --- transport security ---
  /** Read-only: TLS lives in config.yaml because it has to be right before the
   *  server starts listening. This only reports what that produced. */
  tlsStatus: () => get<TlsStatus>("/tls"),
  /** A full-page navigation so the browser runs its own download UI, and
   *  sessionless on the server so a user blocked by an untrusted certificate
   *  can still fetch the CA that unblocks them. 404s outside selfsigned mode. */
  caDownloadUrl: () => `${BASE}/tls/ca`,
  /** What Let's Encrypt would need from this host, before the restart that
   *  would otherwise be the way to find out. The hostname is sent rather than
   *  inferred from the request: an operator on `tls.mode: off` has none
   *  configured, and the browser already knows which name was typed. */
  acmePreflight: (hostname: string) =>
    get<AcmePreflight>(`/tls/acme-preflight?hostname=${encodeURIComponent(hostname)}`),

  // --- destinations ---
  listDestinations: () => get<DestinationWithRouting[]>("/destinations"),
  getDestination: (id: DestinationId) =>
    get<DestinationWithRouting>(`/destinations/${id}`),
  /**
   * `warnings` names any platform-specific settings the server dropped because
   * this destination's platform cannot send them — a COPPA declaration left
   * behind by a platform change, say. Present only when something was dropped.
   */
  createDestination: (d: Partial<Destination>) =>
    post<{ destination: Destination; warnings?: string[] }>("/destinations", d),
  /**
   * `applied` is how the save took effect, read back after the reconcile:
   * "live" when the running FFmpeg kept running (a level went over its command
   * channel, or nothing it sends changed), "restart" when this save replaced
   * it, with `reason` saying why where it is not plain. Absent when nothing was
   * running to apply it to, or when the reconcile failed.
   */
  updateDestination: (id: DestinationId, d: Partial<Destination>) =>
    put<DestinationWithRouting & { warnings?: string[]; applied?: SaveApplied; reason?: string }>(
      `/destinations/${id}`,
      d,
    ),
  /** Always confirmed, because the only caller is behind the dashboard's own
   *  confirm dialog. The server asks for it only when the row carries a
   *  broadcast in testing or live -- deleting that ends the broadcast, which on
   *  YouTube is terminal -- and ignores it otherwise. */
  deleteDestination: (id: DestinationId) =>
    delWithBody<{ status: string; warnings?: string[]; reconcileFailed?: boolean }>(`/destinations/${id}`, {
      confirm: true,
    }),
  /** Display order only — the server does not restart anything for this. */
  reorderDestinations: (ids: DestinationId[]) =>
    put<{ ids: DestinationId[] }>("/destinations/order", { ids }),
  startDestination: (id: DestinationId) =>
    post<{ enabled: boolean }>(`/destinations/${id}/start`),
  /** `now` is the broadcast delay's "Stop now" (#11): the buffered tail is
   *  cut instead of airing. It also cuts a tail that is already draining. */
  stopDestination: (id: DestinationId, now = false) =>
    post<{ enabled: boolean; drainingSeconds?: number; cut?: boolean }>(
      `/destinations/${id}/stop${now ? "?now=true" : ""}`,
    ),
  restartDestination: (id: DestinationId) =>
    post<{ status: string }>(`/destinations/${id}/restart`),
  /** The broadcast delay's Dump: drops the newest part of the buffer and keeps
   *  the destination on the air. `seconds` drops at least that much; omitted
   *  (or 0) drops everything since the last dump point, so no body is sent.
   *  The delay stays shorter until the destination next starts. 409, with the
   *  server's reason as the message, when there is nothing to dump. */
  dumpDestinationDelay: (id: DestinationId, seconds?: number) =>
    // 0 travels: it is "everything since the last dump point" and overrides
    // the destination's own default, which an absent body would apply.
    post<DelayDumpResult>(`/destinations/${id}/delay/dump`, seconds === undefined ? undefined : { seconds }),
  /** Stop every destination. Carries `confirm` because the server refuses this
   *  route without it: it ends every live broadcast on the install, and a
   *  broadcast that has ended cannot be resumed. The dialog in front of this
   *  call is what the flag attests to -- the server cannot see that dialog, so
   *  a caller that never showed one is exactly who the refusal is for. */
  stopAllDestinations: () =>
    post<BulkDestReport>("/destinations/stop-all", { confirm: true }),
  /** What a stop-all would end right now: the server's count, from each row's recorded phase.
   *  The Stop dialog shows this and nothing local, so the dialog and the stop agree. Read-only. */
  stopImpact: () =>
    get<{ destinations: number; youtubeBroadcasts: number }>("/destinations/stop-impact"),
  refreshStreamKey: (id: DestinationId) =>
    post<{ destination: Destination }>(`/destinations/${id}/refresh-key`),
  /** Twitch only: a few seconds with bandwidthtest=true, which does not go live. */
  testStreamKey: (id: DestinationId) => post<KeyTestResult>(`/destinations/${id}/test-key`),

  /* --- Facebook broadcast lifecycle -------------------------------------
   *
   *  NEITHER ROUTE BELOW EXISTS ON THE SERVER YET, AND THAT IS STATED HERE
   *  RATHER THAN DISCOVERED AT RUNTIME. internal/oauth/facebook.go has both
   *  capabilities — EndBroadcast at :870 and StreamHealth at :1020 — and
   *  internal/api exposes neither: grepping the package for `EndBroadcast`,
   *  `StreamHealth` or `end_live_video` returns nothing. The UI was the half
   *  that was missing, so the UI is what was built; the handlers are a
   *  separate change and were deliberately NOT written here, because adding a
   *  route that reaches a live platform is not a side effect of building a
   *  card.
   *
   *  So these two functions are the CONTRACT REQUEST, written down in the one
   *  place a handler author will look. The shapes are the Go types as they
   *  already stand, so nothing has to be redesigned to satisfy them:
   *
   *    POST /api/v1/destinations/{id}/facebook/end-broadcast  -> BroadcastEnd
   *      Resolves the destination's Facebook account and live video id, calls
   *      EndBroadcast, and answers its BroadcastEnd verbatim. A refused POST
   *      is a 4xx/5xx with the provider's message, per EndBroadcast's own
   *      note that a failed end is an error rather than a skip — it leaves a
   *      broadcast ON AIR that the operator believes is over.
   *
   *    GET  /api/v1/destinations/{id}/facebook/stream-health -> StreamHealthView
   *      { supported, streams }. supported:false with 200 for a destination on
   *      a platform that publishes no stream health, exactly as the viewer
   *      stats endpoint already answers, so "we cannot ask" stays separable
   *      from "the account is gone". An EMPTY streams list is a 200 and not an
   *      error: a scheduled broadcast has no ingest yet and a live one inside
   *      Facebook's four-second timeout reports nothing.
   *
   *  Until those land, the panel below treats a 404 or 501 as "this server
   *  does not expose it" — a stated absence in muted text, not a fault, and it
   *  stops polling rather than knocking on a missing door every two seconds.
   */
  /** Ends the destination's Facebook live video. See the block above: the
   *  route is not implemented server-side yet. */
  endFacebookBroadcast: (id: DestinationId) =>
    post<BroadcastEnd>(`/destinations/${id}/facebook/end-broadcast`),

  /** The connected YouTube channel's reusable streams, for the stream picker. No keys. */
  youtubeStreams: (accountId: number, destinationId?: DestinationId) =>
    get<{ supported: boolean; reason?: string; streams?: YouTubeStreamRow[] }>(
      `/platforms/accounts/${accountId}/youtube/streams` +
        (destinationId === undefined ? "" : `?destinationId=${destinationId}`),
    ),
  /** The channel's upcoming and active events, for the event picker. No keys. */
  youtubeEvents: (accountId: number, destinationId?: DestinationId) =>
    get<{ supported: boolean; reason?: string; events?: YouTubeEventRow[] }>(
      `/platforms/accounts/${accountId}/youtube/events` +
        (destinationId === undefined ? "" : `?destinationId=${destinationId}`),
    ),
  /** YouTube Studio's own upcoming events for the schedule calendar. The server caches 15 minutes per account. */
  youtubeStudioEvents: () =>
    get<{ events: StudioEventView[]; stale: string[]; refreshedAt?: string }>("/youtube/studio-events"),
  /** The operator's click: turns auto-start on for one event. */
  youtubeEventAutoStart: (accountId: number, eventId: string) =>
    post<{ eventId: string; enableAutoStart: boolean }>(
      `/platforms/accounts/${accountId}/youtube/events/${encodeURIComponent(eventId)}/auto-start`,
    ),
  /* --- YouTube vertical half (#7) ------------------------------------- */
  /** Pairs a YouTube destination with a new 9:16 vertical half. `tier` is a key
   *  from YOUTUBE_VERTICAL_TIERS (lib/youtubeVertical.ts), pinned to the server. */
  createYouTubeVertical: (id: DestinationId, tier: string) =>
    post<{ horizontalId: DestinationId; verticalId: DestinationId; verticalStreamId: string }>(
      `/destinations/${id}/youtube-vertical`,
      { tier },
    ),
  /** The vertical half's health. Served at most once a minute, and only while a half is live. */
  youtubeVerticalStatus: (id: DestinationId) =>
    get<YouTubeVerticalView>(`/destinations/${id}/youtube-vertical`),
  /** Records that the one-time Live Control Room step was done. The server stores it and does not verify it. */
  confirmYouTubeVertical: (id: DestinationId) =>
    post<{ pairingConfirmed: boolean }>(`/destinations/${id}/youtube-vertical/confirm`),
  /** Reads Facebook's view of the encoder feed. Callers must not poll faster
   *  than FACEBOOK_STREAM_HEALTH_INTERVAL_MS — that is Facebook's published
   *  floor, quoted beside the constant in types.ts. See the block above: the
   *  route is not implemented server-side yet. */
  facebookStreamHealth: (id: DestinationId) =>
    get<StreamHealthView>(`/destinations/${id}/facebook/stream-health`),

  // --- debug mode ---
  debugState: () => get<DebugState>("/debug"),
  setDebug: (body: { recording?: boolean; reset?: boolean }) =>
    put<DebugState>("/debug", body),
  /** Downloads the debug bundle.
   *
   *  NOT `<a href download>` like the clip and recording downloads, and the
   *  difference is deliberate rather than incidental: the export is a POST so
   *  that it is CSRF-covered and so that a browser prefetching a link cannot
   *  put an entry in the audit trail. A POST cannot be an anchor, so the body
   *  is fetched and handed to the browser as a blob.
   *
   *  Returns the text and the filename the server chose, so the caller does the
   *  saving — this module does not touch the DOM. */
  exportDebug: async (): Promise<{ text: string; filename: string }> => {
    // Through requestRaw rather than request() because that parses the body
    // as JSON, and this one needs the raw text and the Content-Disposition.
    const resp = await requestRaw("/debug/export", { method: "POST" });
    if (!resp.ok) {
      throw apiErrorFrom(resp.status, await readBody(resp), `export failed (${resp.status})`);
    }
    const text = await resp.text();
    // The server names the file with a timestamp so two bundles in one support
    // thread can be told apart. Fall back only if the header is missing.
    const cd = resp.headers.get("Content-Disposition") ?? "";
    const m = /filename="([^"]+)"/.exec(cd);
    return { text, filename: m?.[1] ?? "polyemesis-debug.json" };
  },

  // --- sources ---
  // A source is one ingested programme. Everything else -- destinations,
  // renditions, recordings -- belongs to exactly one of them. Unscoped calls
  // act on the default source, which is what keeps every other page working
  // without knowing sources exist.
  listSources: (signal?: AbortSignal) => request<SourceView[]>("/sources", { signal }),
  getSource: (id: SourceId) => get<SourceView>(`/sources/${id}`),
  createSource: (s: Partial<Source>) => post<SourceView>("/sources", s),
  updateSource: (id: SourceId, s: Partial<Source>) =>
    put<SourceView>(`/sources/${id}`, s),
  /** `destinations` is the count the confirmation showed the operator
   *  (SourceView.destinations), and it is required: the server refuses the
   *  delete unless it still matches, so a destination added from another tab
   *  after the dialog opened is not swept away by a click that never saw it. */
  /** 204 when there is nothing to say, otherwise 200 with `warnings`: a
   *  scheduled event left on a platform, a schedule switched off. */
  deleteSource: (id: SourceId, destinations: number) =>
    delWithBody<{ warnings?: string[]; reconcileFailed?: boolean } | undefined>(`/sources/${id}`, {
      confirm: true,
      destinations,
    }),
  rotateSourceToken: (id: SourceId) =>
    post<SourceView>(`/sources/${id}/token`),

  // --- renditions ---
  // A rendition is one shared video encode several destinations can select, so
  // N destinations wanting 1080p60 cost one encode rather than N. A destination
  // with no rendition is passthrough, which is the default and costs nothing.
  /** The server's platform catalogue, including researched encoder guidance.
   *  Fetched rather than mirrored: the numbers carry a source and a date, and
   *  a second copy of them in the UI would drift silently. */
  platformPresets: () =>
    get<{ presets: PlatformPresetInfo[]; disclaimer: string }>("/platforms/presets"),
  /** The platform registry: ingest servers, encoder ceilings and codecs.
   *
   *  Seeded from OBS Studio's rtmp-services data, and `provenance` says so —
   *  these are the platforms' published figures, copied, not ours. Shown to
   *  the operator with that attribution rather than as house numbers. */
  listServices: () =>
    get<{ provenance: string; services: ServiceInfo[] }>("/services"),
  listRenditions: () => get<RenditionView[]>("/renditions"),
  /** #661: what this rendition would be doing wrong on that platform.
   *  An unknown platform answers [], because a custom RTMP destination has
   *  nothing published to be outside of. */
  renditionConcerns: (id: number, platform: string, preset = "") =>
    get<RenditionConcern[]>(
      `/renditions/${id}/concerns?platform=${encodeURIComponent(platform)}` +
        (preset ? `&preset=${encodeURIComponent(preset)}` : ""),
    ),
  createRendition: (r: Partial<Rendition>) =>
    post<{ rendition: Rendition }>("/renditions", r),
  updateRendition: (id: number, r: Partial<Rendition>) =>
    put<{ rendition: Rendition }>(`/renditions/${id}`, r),
  /** Succeeds even while destinations use it — they drop to passthrough, and
   *  the response says how many did. */
  deleteRendition: (id: number) => del<RenditionDeleted>(`/renditions/${id}`),
  restartRendition: (id: number) =>
    post<{ status: string }>(`/renditions/${id}/restart`),
  renditionPresets: () =>
    get<{
      presets: RenditionPreset[];
      disclaimer: string;
      bounds: RenditionBounds;
    }>("/renditions/presets"),
  /** The fonts on disk for text overlays, plus whether this FFmpeg can draw
   *  text at all.
   *
   *  A listing rather than a compiled-in list: <data>/fonts holds the built-ins
   *  AND anything the operator dropped in, and a hardcoded array would show two
   *  entries forever. `textSupported` is false on a build without libfreetype,
   *  where drawtext does not exist and the settings would never render. */
  fonts: () =>
    get<{
      fonts: FontInfo[];
      defaultFont: string;
      dir: string;
      textSupported: boolean;
    }>("/fonts"),
  /** Every known encoder, each with whether it actually encoded a frame on this
   *  machine and why not when it did not. The list is deliberately complete:
   *  "h264_nvenc — no NVENC capable device found" tells the user their container
   *  is missing --gpus, where a silently shorter list teaches them nothing. */
  listEncoders: () => get<EncoderList>("/encoders"),
  /** Re-run the GPU scan and every test encode before answering.
   *
   *  A GET because it is a read of the machine's current state — the same
   *  answer, not from the cache. Hardware moves after launch: a driver package
   *  upgrades, a card is passed into the container, a laptop comes back from
   *  suspend with a render node that now opens. Takes a few seconds, and is
   *  single-flighted server-side so a second click costs nothing. */
  redetectEncoders: () => get<EncoderList>("/encoders?redetect=1"),

  // --- routing ---
  /** Compiles against the engine's live source layout, which is what makes the
   *  filter string under the editor honest: it comes from the same Go code
   *  that will run, not from a TypeScript reimplementation. */
  compileRouting: (profile: RoutingProfile, sourceId?: number | null) =>
    post<{ routing: RoutingResult; profile: RoutingProfile }>(
      "/routing/compile" + sourceQuery(sourceId),
      { profile },
    ),
  listPresets: () =>
    get<{ presets: Preset[]; defaults: PresetOpts }>("/routing/presets"),
  applyPreset: (id: string, opts: PresetOpts, sourceId?: number | null) =>
    post<{ profile: RoutingProfile; routing: RoutingResult }>(
      `/routing/presets/${encodeURIComponent(id)}` + sourceQuery(sourceId),
      opts,
    ),

  /** Describe the ingest's tracks: role, label, language, denoise.
   *
   *  Annotations belong to the SOURCE, not to a destination — "track 2 is the
   *  licensed music" is one fact, and every destination's role policy resolves
   *  against it. They are read back from `GET /source`.
   *
   *  A server that predates the feature has no route here and answers 404. The
   *  routing editor treats that as "not stored yet" and keeps editing locally
   *  rather than refusing the whole page: a missing endpoint is not a reason to
   *  take the mixer away.
   *
   *  `sourceId` is WHICH programme's tracks these describe, and it is not
   *  optional in spirit — see sourceQuery and #497. This write restarts the
   *  live destinations whose graph it changes, so an unscoped one restarted a
   *  programme the operator was not looking at. */
  putAnnotations: (annotations: TrackAnnotation[], sourceId?: number | null) =>
    put<{ annotations: TrackAnnotation[] | null }>(
      "/source/annotations" + sourceQuery(sourceId),
      { annotations },
    ),

  // --- recordings ---
  listRecordings: () => get<Recording[]>("/recordings"),
  recordingUsage: () => get<DiskUsage>("/recordings/usage"),
  deleteRecording: (id: number) => del<{ status: string }>(`/recordings/${id}`),
  downloadUrl: (id: number) => `${BASE}/recordings/${id}/download`,
  /** One recording's chat as saved beside it (or built from the chat history
   *  when none was saved). Fetched, not navigated: see lib/chatExport.ts. */
  recordingChatUrl: (id: number, format: "json" | "vtt") => `${BASE}/recordings/${id}/chat?format=${format}`,
  /** Any window of stored chat, streamed. A plain URL for the browser to save. */
  chatExportUrl: (p: { from: Date; to: Date | null; platform: string; format: ChatExportFormat }) =>
    chatExportUrl(BASE, p),

  // --- go-live metadata ---
  // The composer's own fetch used to live in Dashboard.tsx, and it parsed a
  // proxy's HTML error page with a bare JSON.parse and never reported a 401 to
  // lib/session.ts. Here the routes get request()'s handling of both.
  metadata: () => get<{ targets: MetaTarget[]; last?: MetaJob }>("/metadata"),
  metadataBroadcastWindow: () =>
    get<{ accounts: BroadcastWindowRow[] }>("/metadata/broadcast-window"),
  pushMetadata: (body: MetaPushRequest) => post<MetaJob>("/metadata/push", body),
  metadataPushJob: (id: string) =>
    get<MetaJob>(`/metadata/push/${encodeURIComponent(id)}`),

  // --- playout (the public origin) ---
  // Distinct from the dashboard preview: that is an admin-only 360p re-encode,
  // this is the viewer-facing HLS/DASH origin. Variant configuration lives in
  // Settings.playout and is saved through putSettings; everything here is the
  // publishing half — who may watch, and what the player page says.
  playout: () => get<PlayoutAdminView>("/playout"),
  /** Partial: an omitted field is left alone rather than blanked. */
  updatePlayoutPublish: (body: {
    protection?: PlayoutProtection;
    title?: string;
    description?: string;
    offlineMessage?: string;
    offlineClipJob?: number;
    vodUrl?: string;
  }) =>
    put<{
      protection: PlayoutProtection;
      title: string;
      description: string;
      offlineMessage?: string;
      offlineClipJob?: number;
      vodUrl?: string;
    }>("/playout/publish", body),
  /** Mints a new playback secret, which is the revocation mechanism: every
   *  link already handed out stops working. */
  rotatePlayoutToken: () =>
    post<{ token: string; urls: PlayoutUrls }>("/playout/token"),
  resetPlayoutAnalytics: () => post<unknown>("/playout/analytics/reset"),

  /** The public player's read. Unauthenticated, so it is called with a plain
   *  fetch rather than through `request`, which assumes a session. `token` is
   *  the shared playback secret from a /watch/:token link. */
  playoutPublic: async (token?: string): Promise<PlayoutPublicView> => {
    const url = BASE + "/playout/public" + tokenQuery(token);
    // credentials are included so the cookie the server hands back on the
    // first authorised request carries the following ones.
    const resp = await fetch(url, { credentials: "same-origin" });
    if (!resp.ok) {
      throw new ApiError(resp.status, `request failed (${resp.status})`);
    }
    return (await resp.json()) as PlayoutPublicView;
  },
  /** Poster image URL. A plain <img> src, so the token rides in the query. */
  playoutPosterUrl: (token?: string) =>
    BASE + "/playout/poster.jpg" + tokenQuery(token),
  /** The offline card's looping clip. A <video> src, so like the poster the
   *  token rides in the query: the playback cookie is scoped to /playout/. */
  playoutOfflineClipUrl: (path: string, token?: string) => path + tokenQuery(token),
  /** One QoE beacon. Unauthenticated like playoutPublic; the token goes in a
   *  header so it never lands in a URL, and `keepalive` lets the final
   *  beacon outlive the page. Failures are swallowed: a report about playback
   *  must never disturb playback. */
  playoutBeacon: async (beacon: BeaconV1, token?: string): Promise<boolean> => {
    const headers: Record<string, string> = { "Content-Type": "application/json" };
    if (token) headers["X-Playout-Token"] = token;
    try {
      const resp = await fetch(BASE + "/playout/beacon", {
        method: "POST",
        headers,
        body: JSON.stringify(beacon),
        keepalive: true,
        credentials: "omit",
      });
      return resp.ok;
    } catch {
      return false;
    }
  },

  // --- monitoring ---
  /** Every process is called `ingest`, `recorder`, `preview` or `meters` in
   *  EVERY engine — the name says what the child does, not which programme it
   *  does it for — so without `sourceId` a multi-source install served
   *  programme 1's FFmpeg log for a question about programme 2 (#497). The
   *  server now refuses instead of answering for the wrong one. */
  /* REQUIRED, for the same reason status/source/levels are: handleListProcesses
     and handleProcessLogs both call scopedEngine, which refuses with 400
     source_required on any install with two programmes. Optional meant
     MonitoringPage simply never passed one and the whole page was dead there. */
  listProcesses: (sourceId: number | null) =>
    get<ProcessInfo[]>("/processes" + sourceQuery(sourceId)),
  listTimeline: (limit = 50) => get<TimelineRow[]>(`/timeline?limit=${limit}`),
  processLogs: (name: string, sourceId: number | null) =>
    get<{ name: string; command: string; lines: LogLine[] | null }>(
      `/processes/${encodeURIComponent(name)}/logs` + sourceQuery(sourceId),
    ),

  // --- expert mode ---
  //
  // Preview and dry-run are POSTs because they carry a candidate edit in the
  // body, not because they change anything: neither writes.
  getExpert: (id: DestinationId) => get<ExpertResponse>(`/destinations/${id}/expert`),
  previewExpert: (id: DestinationId, args: ExpertArgs) =>
    post<ExpertResponse>(`/destinations/${id}/expert/preview`, args),
  dryRunExpert: (id: DestinationId, args: ExpertArgs) =>
    post<DryRunResult>(`/destinations/${id}/expert/dry-run`, args),
  putExpert: (id: DestinationId, args: ExpertArgs & { confirm: boolean }) =>
    put<ExpertResponse>(`/destinations/${id}/expert`, args),
  deleteExpert: (id: DestinationId) => del<ExpertResponse>(`/destinations/${id}/expert`),

  // --- background jobs ---
  //
  // Nothing here starts work directly. Every call either reads the queue or
  // changes the policy that decides when the queue may have the machine; the
  // stream always wins, and that is the architecture rather than a setting.
  //
  // Each of these answers 503 on a server with no queue wired, which the pages
  // treat as "this capability is absent" rather than as an error.
  jobsOverview: () => get<JobsOverview>("/jobs/overview"),
  listJobs: (opts: {
    states?: (JobState | "active")[];
    kinds?: string[];
    recordingId?: number;
    limit?: number;
  } = {}) => {
    const q = new URLSearchParams();
    if (opts.states?.length) q.set("state", opts.states.join(","));
    if (opts.kinds?.length) q.set("kind", opts.kinds.join(","));
    if (opts.recordingId) q.set("recordingId", String(opts.recordingId));
    if (opts.limit) q.set("limit", String(opts.limit));
    const qs = q.toString();
    return get<{ jobs: JobView[]; stats: JobStats; paused: boolean }>(
      "/jobs" + (qs ? `?${qs}` : ""),
    );
  },
  cancelJob: (id: number) => post<JobView>(`/jobs/${id}/cancel`),
  retryJob: (id: number) => post<JobView>(`/jobs/${id}/retry`),
  /** Releases ONE job from the governor's gates. Deliberately not per-kind:
   *  "run this one now" must not become "and every one from now on". */
  releaseJob: (id: number) =>
    post<{ released: boolean; governed: boolean }>(`/jobs/${id}/release`),
  deleteJob: (id: number) => del<{ status: string }>(`/jobs/${id}`),
  pauseJobs: () => post<{ paused: boolean }>("/jobs/pause"),
  resumeJobs: () => post<{ paused: boolean }>("/jobs/resume"),
  purgeJobs: (body: { days?: number; keep?: number }) =>
    post<{ purged: number }>("/jobs/purge", body),

  /** `restartRequired` is true when concurrency changed: the queue fixes that
   *  when it is constructed, so the new value is saved but not yet live. */
  putJobPolicy: (policy: PostProdSettings) =>
    put<{
      policy: PostProdSettings;
      kinds: JobKindInfo[];
      restartRequired: boolean;
    }>("/jobs/policy", policy),

  // --- the media library ---
  library: () => get<LibraryView>("/library"),
  librarySession: (id: number) =>
    get<{ session: LibrarySession; recordings: LibraryRecording[] }>(
      `/library/sessions/${id}`,
    ),
  /** Omitting `recordings` leaves the membership alone, so renaming a session
   *  cannot silently empty it. */
  updateLibrarySession: (id: number, m: Metadata & { recordings?: number[] }) =>
    put<LibrarySession>(`/library/sessions/${id}`, m),
  /** Re-runs the grouping backfill: additive, idempotent, and it never merges
   *  a grouping a human has already split. */
  regroupSessions: () =>
    post<{
      created: number;
      assigned: number;
      extended: number;
      groups: number;
      pruned: number;
    }>("/library/sessions/regroup"),

  libraryRecording: (id: number) =>
    get<{ recording: LibraryRecording; transcriptTracks: TranscriptTrack[] | null }>(
      `/library/recordings/${id}`,
    ),
  transcript: (id: number) =>
    get<TranscriptView>(`/library/recordings/${id}/transcript`),
  /** A caption file for one recording (#8): the stored transcript, or with
   *  source "live" the captions viewers saw during the broadcast, lined up with
   *  the recording. A plain URL, because it is a download and a <track> src:
   *  the session cookie authorises it like downloadUrl. */
  captionExportUrl: (id: number, format: CaptionExportFormat, source: CaptionExportSource = "recording") =>
    `${BASE}/library/recordings/${id}/transcript/export?format=${format}` +
    (source === "live" ? "&source=live" : ""),
  deleteTranscript: (id: number, track?: number) =>
    del<{ status: string }>(
      `/library/recordings/${id}/transcript` +
        (track === undefined ? "" : `?track=${track}`),
    ),
  /** The manual half of the free-diarization story: the tracks already
   *  separate the voices, this is where "track 2" becomes "Ana". */
  setTranscriptSpeaker: (id: number, track: number, speaker: string) =>
    put<{ track: number; speaker: string }>(
      `/library/recordings/${id}/speaker`,
      { track, speaker },
    ),

  /** The headline feature. A GET with query parameters, so a result is a place:
   *  it survives being bookmarked, shared and reloaded. */
  searchTranscripts: (p: SearchParams) => {
    const q = new URLSearchParams();
    q.set("q", p.q);
    if (p.prefix) q.set("prefix", "1");
    if (p.raw) q.set("raw", "1");
    if (p.recordingId) q.set("recordingId", String(p.recordingId));
    if (p.sessionId) q.set("sessionId", String(p.sessionId));
    if (p.track !== undefined) q.set("track", String(p.track));
    if (p.speaker) q.set("speaker", p.speaker);
    if (p.since) q.set("since", p.since);
    if (p.until) q.set("until", p.until);
    if (p.order) q.set("order", p.order);
    if (p.limit !== undefined) q.set("limit", String(p.limit));
    if (p.offset !== undefined) q.set("offset", String(p.offset));
    if (p.context !== undefined) q.set("context", String(p.context));
    return get<SearchResults>(`/library/search?${q.toString()}`);
  },

  /** Queue one piece of post-production about one recording. The response's
   *  `created` is false when the queue folded it into work already running,
   *  which is what stops a double click transcribing twice. */
  submitRecordingJob: (id: number, kind: RecordingJobKind, body: Record<string, unknown> = {}) =>
    post<{ job: JobView; created: boolean }>(
      `/library/recordings/${id}/jobs/${encodeURIComponent(kind)}`,
      body,
    ),

  /** A derived file's URL. Used as a <video> or <img> src, so it has to be a
   *  plain authenticated GET — a media element attaches no headers of its own. */
  libraryMediaUrl: (id: number, file: string) =>
    `${BASE}/library/recordings/${id}/media/${encodeURIComponent(file)}`,

  // --- unified chat ---
  //
  // Live messages do NOT come through here. They arrive on the WebSocket as
  // `chat` and `chatState` events; these four are the scrollback a freshly
  // opened pane needs plus the three things a socket cannot do.
  //
  // `configured: false` is the answer on a server with no chat wired, rather
  // than a 503, because the stored scrollback is still worth showing and a
  // page that refuses to render teaches the operator nothing.
  chatOverview: (limit?: number) =>
    get<ChatOverview>("/chat" + (limit ? `?limit=${limit}` : "")),
  /** Find a message again, by its text or by who said it.
   *
   *  Server-side and against the database, not the pane: the timeline holds one
   *  session's worth of messages and "where did that comment go" is exactly the
   *  question it cannot answer. Bounded by the chat retention setting, which is
   *  why the response carries a note saying so. */
  chatSearch: (opts: { q: string; platform?: ChatPlatform; limit?: number }) => {
    const p = new URLSearchParams({ q: opts.q });
    if (opts.platform) p.set("platform", opts.platform);
    if (opts.limit) p.set("limit", String(opts.limit));
    return get<ChatSearchResult>(`/chat/search?${p.toString()}`);
  },
  /** Fan-out. Answers 200 even when every platform failed: the per-platform
   *  verdicts are the answer, and a status code cannot say "Twitch took it and
   *  YouTube did not". */
  sendChat: (text: string, target?: ChatSendTarget) =>
    post<ChatSendResponse>("/chat/send", { text, ...target }),
  /** Which connected chats are live right now: what a send with no target uses. */
  chatLive: () => get<ChatLiveView>("/chat/live"),
  /** Answer one message on the platform that issued it. Not a fan-out: the
   *  response carries a single result. asBot posts as the platform's bot
   *  identity where it has one (Kick). */
  replyChat: (
    to: { platform: ChatPlatform; account?: string; id: string },
    text: string,
    asBot = false,
  ) =>
    post<ChatSendResponse>("/chat/send", {
      text,
      replyTo: { platform: to.platform, account: to.account ?? "", id: to.id },
      asBot,
    }),
  /** Moderator delete, on the platform that issued the id. A platform that
   *  cannot do it answers with a sentence saying so and naming where it can be
   *  done instead — the button is never hidden on a guess. */
  deleteChatMessage: (m: { platform: ChatPlatform; account?: string; id: string }) => {
    const q = new URLSearchParams({ platform: m.platform, id: m.id });
    if (m.account) q.set("account", m.account);
    return del<{ status: string }>(`/chat/messages?${q.toString()}`);
  },

  /** Hide a message. scope "local" affects this server only and viewers still
   *  see it; scope "platform" hides it from viewers, and only Facebook can. */
  hideChatMessage: (m: {
    platform: ChatPlatform;
    account?: string;
    id: string;
    scope: "local" | "platform";
    hidden?: boolean;
  }) => {
    const q = new URLSearchParams({ platform: m.platform, id: m.id, scope: m.scope });
    if (m.account) q.set("account", m.account);
    if (m.hidden === false) q.set("hidden", "false");
    return post<ChatModerationResult>(`/chat/messages/hide?${q.toString()}`, {});
  },

  /** Ban or time a viewer out. Seconds, always — the server converts for the
   *  platforms that count in minutes. Omit seconds for a permanent ban. */
  banChatUser: (m: {
    platform: ChatPlatform;
    account?: string;
    userId: string;
    seconds?: number;
    reason?: string;
    /** X only: mute and remove this message in the same platform call. */
    messageId?: string;
  }) => {
    const q = new URLSearchParams({ platform: m.platform, userId: m.userId });
    if (m.account) q.set("account", m.account);
    if (m.seconds && m.seconds > 0) q.set("seconds", String(m.seconds));
    if (m.reason) q.set("reason", m.reason);
    if (m.messageId) q.set("messageId", m.messageId);
    return post<ChatModerationResult>(`/chat/bans?${q.toString()}`, {});
  },

  /** X's muted viewers, with when each timed mute ends. */
  getChatMutes: (account: string | undefined) => {
    const q = new URLSearchParams({ platform: "x" });
    if (account) q.set("account", account);
    return get<{ mutes: ChatMute[]; truncated?: boolean }>(`/chat/mutes?${q.toString()}`);
  },
  /** X's chat moderators. They act across every broadcast the account hosts. */
  getChatModerators: (account: string | undefined) => {
    const q = new URLSearchParams({ platform: "x" });
    if (account) q.set("account", account);
    return get<{ moderators: XChatModerator[]; appliesToAllBroadcasts: boolean }>(`/chat/moderators?${q.toString()}`);
  },
  addChatModerator: (account: string | undefined, userId: string) => {
    const q = new URLSearchParams({ platform: "x", userId });
    if (account) q.set("account", account);
    return post<{ ids: string[] }>(`/chat/moderators?${q.toString()}`, {}).finally(() => invalidateRoles("x", account));
  },
  removeChatModerator: (account: string | undefined, userId: string) => {
    const q = new URLSearchParams({ platform: "x", userId });
    if (account) q.set("account", account);
    return del<{ ids: string[] }>(`/chat/moderators?${q.toString()}`).finally(() => invalidateRoles("x", account));
  },

  unbanChatUser: (m: { platform: ChatPlatform; account?: string; userId: string }) => {
    const q = new URLSearchParams({ platform: m.platform, userId: m.userId });
    if (m.account) q.set("account", m.account);
    return del<ChatModerationResult>(`/chat/bans?${q.toString()}`);
  },

  /** Who may moderate a YouTube live chat. Costs 50 quota units a read, so it
   *  is only ever called on an explicit request. */
  youTubeChatModerators: (m: { platform: ChatPlatform; account?: string }) => {
    const q = new URLSearchParams({ platform: m.platform });
    if (m.account) q.set("account", m.account);
    return get<{ moderators: ChatModerator[] }>(`/chat/moderators?${q.toString()}`);
  },
  addYouTubeChatModerator: (m: { platform: ChatPlatform; account?: string; channelId: string }) => {
    const q = new URLSearchParams({ platform: m.platform, channelId: m.channelId });
    if (m.account) q.set("account", m.account);
    return post<ChatModerator>(`/chat/moderators?${q.toString()}`, {});
  },
  removeYouTubeChatModerator: (m: { platform: ChatPlatform; account?: string; id: string }) => {
    const q = new URLSearchParams({ platform: m.platform, id: m.id });
    if (m.account) q.set("account", m.account);
    return del<ChatModerationResult>(`/chat/moderators?${q.toString()}`);
  },

  /** One person's recent messages, from this server's own scrollback. No
   *  platform publishes a chat-history API; see ChatUserCard. */
  chatUser: (m: { platform: ChatPlatform; account?: string; authorId: string; limit?: number }) => {
    const q = new URLSearchParams({ platform: m.platform, authorId: m.authorId });
    // The account narrows the card's sanction to the channel it was opened
    // from: a ban is per channel.
    if (m.account) q.set("account", m.account);
    if (m.limit) q.set("limit", String(m.limit));
    return get<ChatUserCard>(`/chat/users?${q.toString()}`);
  },

  /** The operator's private note and tags about one viewer. Admin-only
   *  personal data; an empty note answers for a viewer with none. */
  viewerNote: (m: { platform: ChatPlatform; account?: string; authorId: string }) => {
    const q = new URLSearchParams({ platform: m.platform, authorId: m.authorId });
    if (m.account) q.set("account", m.account);
    return get<ViewerNote>(`/chat/users/notes?${q.toString()}`);
  },
  saveViewerNote: (m: { platform: ChatPlatform; account?: string; authorId: string }, body: { note: string; tags: string[] }) => {
    const q = new URLSearchParams({ platform: m.platform, authorId: m.authorId });
    if (m.account) q.set("account", m.account);
    return put<ViewerNote>(`/chat/users/notes?${q.toString()}`, body);
  },
  deleteViewerNote: (m: { platform: ChatPlatform; account?: string; authorId: string }) => {
    const q = new URLSearchParams({ platform: m.platform, authorId: m.authorId });
    if (m.account) q.set("account", m.account);
    return del<{ status: string }>(`/chat/users/notes?${q.toString()}`);
  },
  /** Every tagged viewer, tags only (never the note text), for the chat list's badge. */
  viewerTags: () => get<ViewerTagList>("/chat/users/notes"),

  /** Put a message a rule held back on the overlays ("Show on overlay"). 404
   *  when it is no longer held: released already, removed, or past ten minutes. */
  releaseChatFlag: (m: { platform: ChatPlatform; account?: string; id: string }) => {
    const q = new URLSearchParams({ platform: m.platform, id: m.id });
    if (m.account) q.set("account", m.account);
    return post<{ status: string; detail: string }>(`/chat/flags/release?${q.toString()}`, {});
  },

  /** What automod flagged, newest first (UX Council A48). */
  chatFlags: (m: { platform?: ChatPlatform; limit?: number } = {}) => {
    const q = new URLSearchParams();
    if (m.platform) q.set("platform", m.platform);
    if (m.limit) q.set("limit", String(m.limit));
    const qs = q.toString();
    const query = qs ? `?${qs}` : "";
    return get<ChatFlagsResult>(`/chat/flags${query}`);
  },

  /** Channel-wide chat rules. Only Twitch publishes an API for these, and an
   *  omitted field means "leave it alone" rather than "turn it off". */
  /** The room's CURRENT rules, read from the platform, so the rules card shows
   *  the real state instead of assuming every mode is off. */
  getChatSettings: (platform: ChatPlatform, account: string | undefined) => {
    const q = new URLSearchParams({ platform });
    if (account) q.set("account", account);
    return get<ChatSettings>(`/chat/settings?${q.toString()}`);
  },
  updateChatSettings: (platform: ChatPlatform, account: string | undefined, s: ChatSettings) => {
    const q = new URLSearchParams({ platform });
    if (account) q.set("account", account);
    return patch<{ status: string }>(`/chat/settings?${q.toString()}`, s);
  },

  // --- viewer activity ---
  /** Newest first. Admin-only: a read-scoped token is refused with 403. */
  getActivity: (opts: { limit?: number; platform?: string; kind?: ActivityKind } = {}) => {
    const q = new URLSearchParams();
    if (opts.limit) q.set("limit", String(opts.limit));
    if (opts.platform) q.set("platform", opts.platform);
    if (opts.kind) q.set("kind", opts.kind);
    const qs = q.toString();
    const query = qs ? `?${qs}` : "";
    return get<ActivityFeedResponse>(`/activity${query}`);
  },
  getActivitySources: () => get<ActivitySourcesResponse>("/activity/sources"),
  /** Sends a synthetic event through the same path a real one takes. 429 when
   *  sent faster than 2/s; 400 on an unknown kind or platform. */
  sendTestActivity: (body: ActivityTestRequest) => post<ActivityTestResponse>("/activity/test", body),
  /** Draws a held alert on the overlay again. 404 when it is no longer held
   *  or is not an overlay kind. */
  replayActivity: (id: string) =>
    post<{ replayed: boolean }>(`/activity/${encodeURIComponent(id)}/replay`),
  /** Twitch channel tools: one /chat/twitch/{resource} path, the method is the
   *  verb. Reads and deletes carry their parameters in the query; the rest in a
   *  JSON body. See docs/API.md, "Twitch channel tools". */
  twitchTool: {
    read: <T,>(resource: string, account: string | undefined, params: Record<string, string> = {}) =>
      get<T>(`/chat/twitch/${resource}${twitchToolQuery(account, params)}`),
    post: <T,>(resource: string, account: string | undefined, body: unknown) =>
      post<T>(`/chat/twitch/${resource}${twitchToolQuery(account)}`, body ?? {}).finally(() => {
        if (resource === "roles") invalidateRoles("twitch", account);
      }),
    put: <T,>(resource: string, account: string | undefined, body: unknown) =>
      put<T>(`/chat/twitch/${resource}${twitchToolQuery(account)}`, body),
    patch: <T,>(resource: string, account: string | undefined, body: unknown) =>
      patch<T>(`/chat/twitch/${resource}${twitchToolQuery(account)}`, body),
    remove: <T,>(resource: string, account: string | undefined, params: Record<string, string>) =>
      del<T>(`/chat/twitch/${resource}${twitchToolQuery(account, params)}`).finally(() => {
        if (resource === "roles") invalidateRoles("twitch", account);
      }),
  },

  // --- platforms ---
  platformGuides: () => get<SetupGuide[]>("/platforms/guides"),
  listCreds: () => get<PlatformCreds[]>("/platforms/credentials"),
  putCreds: (platform: string, clientId: string, clientSecret: string) =>
    put<{ platform: string; hasSecret: boolean; check: CredentialCheck }>(
      `/platforms/credentials/${platform}`,
      { clientId, clientSecret },
    ),
  /** Re-runs the check against what is stored, so an operator who has just
   *  fixed something in the platform console can retest without pasting the
   *  secret again -- which most consoles show exactly once. */
  checkCreds: (platform: string) =>
    post<CredentialCheck>(`/platforms/credentials/${platform}/check`),
  /** Starts the device code flow: the way to connect an account from a box no
   *  platform can redirect back to.
   *
   *  A POST despite creating no row, because it makes an outbound call to the
   *  platform — the same reasoning that makes `checkCreds` one. */
  startDeviceAuth: (platform: string) =>
    post<DeviceAuth>(`/platforms/credentials/${platform}/device`),
  /** Redeems the device code ONCE.
   *
   *  It does not loop and it does not sleep: pacing is the caller's, because a
   *  request that slept for the code's lifetime could not be cancelled. Wait
   *  `devicePollDelayMs(res.retryInSeconds)` between calls — the platform
   *  rate-limits the operator's whole app, not this feature. */
  pollDeviceAuth: (platform: string, handle: string) =>
    post<DevicePoll>(`/platforms/credentials/${platform}/device/poll`, { handle }),
  /** Removes the app's credentials ANYWAY. For a caller whose own dialog has
   *  already said what removing them costs; the accounts stay connected until
   *  their tokens expire. */
  confirmDeleteCreds: (platform: string) =>
    delWithBody<{ status: string }>(`/platforms/credentials/${platform}`, { confirm: true }),
  listAccounts: () => get<PlatformAccount[]>("/platforms/accounts"),
  /** Disconnects an account, UNCONFIRMED.
   *
   *  Rejects with `ApiError(409, …, ACCOUNT_IN_USE)` whenever a destination on
   *  the account is enabled or mid-broadcast — which on a normal install is
   *  most accounts, so this rejection is the expected path and not a fault.
   *  `isAccountInUse(err)` narrows it; `err.destinations` says which rows.
   *  Nothing has been deleted when it rejects. */
  deleteAccount: (id: number) => del<AccountDeleted>(`/platforms/accounts/${id}`),
  /** Disconnects an account ANYWAY, after the operator has read the list.
   *
   *  A SEPARATE FUNCTION rather than `deleteAccount(id, true)`, because a
   *  boolean at a call site says nothing about what it turns off. This name
   *  does, and it means the override is one grep away from being audited. The
   *  200 carries the same destination list back as a past-tense warning. */
  confirmDeleteAccount: (id: number) =>
    delWithBody<AccountDeleted>(`/platforms/accounts/${id}`, { confirm: true }),
  /** The live viewer count for one connected account.
   *
   *  200 in every non-fatal case, including the two that look like failures and
   *  are not: a platform polyemesis cannot ask answers `supported:false` with a
   *  reason, and an offline channel answers `live:false`. Neither is an error,
   *  so neither throws — only a real fault (the account is gone, the platform
   *  refused the token) reaches the catch. `viewerCount` is absent rather than
   *  zero when the platform declined to say; see AccountStats. */
  accountStats: (id: number) =>
    get<AccountStats>(`/platforms/accounts/${id}/stats`),
  /** Cross-platform analytics (Wave 4 #4). Admin-only: a read token is
   *  refused. None of these calls a platform; they read what the sampler kept. */
  analytics: {
    live: () => get<AnalyticsLive>("/analytics/live"),
    streams: () => get<{ streams: AnalyticsStream[] }>("/analytics/streams"),
    report: (id: number) => get<AnalyticsReport>(`/analytics/streams/${id}`),
    /** A download link, not XHR: the browser saves the file. */
    csvUrl: (id: number) => `${BASE}/analytics/streams/${id}?format=csv`,
  },
  /** A full-page navigation, not XHR: the platform's consent screen owns the tab. */
  connectUrl: (platform: string) => `${BASE}/oauth/${platform}/start`,

  hooks: {
    meta: () => get<HookMeta>("/hooks/meta"),
    list: () => get<Hook[]>("/hooks"),
    create: (body: Partial<Hook> & { url: string; secret?: string }) =>
      post<HookCreated>("/hooks", body),
    update: (id: number, body: Partial<Hook> & { secret?: string }) =>
      put<Hook>(`/hooks/${id}`, body),
    remove: (id: number) => del<{ status: string }>(`/hooks/${id}`),
    test: (id: number, trigger?: HookTrigger) => {
      const query = trigger ? `?trigger=${trigger}` : "";
      return post<HookTestResult>(`/hooks/${id}/test${query}`, {});
    },
    deliveries: (id: number) => get<HookDelivery[]>(`/hooks/${id}/deliveries`),
  },

  storage: {
    list: () => get<StorageTargetList>("/storage/targets"),
    create: (body: StorageTargetBody) => post<StorageTarget>("/storage/targets", body),
    update: (id: number, body: StorageTargetBody) => put<StorageTarget>(`/storage/targets/${id}`, body),
    /** Always deletes. `warning` and `unabortedUploads` say which unfinished
     *  uploads could not be aborted on the service and keep billing. */
    remove: (id: number) =>
      del<{
        status: string;
        warning?: string;
        unabortedUploads?: { key: string; uploadId: string; relPath: string }[];
      }>(`/storage/targets/${id}`),
    /** Session-only: put, get and delete a small object; reports the failed step. */
    test: (body: StorageTargetBody) => post<StorageTestResult>("/storage/targets/test", body),
    /** Retry now: every failed or stuck item on the target. */
    retry: (id: number) => post<{ retried: number }>(`/storage/targets/${id}/retry`, {}),
  },
  /** Retry now for one recording's failed or stuck uploads, on every target. */
  retryRecordingOffload: (id: number) =>
    post<{ retried: number }>(`/library/recordings/${id}/offload/retry`, {}),
};

/** What the install says about a token: see GET /auth/connection. */
export interface ConnectionInfo {
  name: string;
  prefix: string;
  scope: string;
  adminScope: boolean;
}

/**
 * The answer to a pasted token. `refused` is the install saying no (a bad or
 * revoked token); `unreachable` is the request never arriving; `failed` is
 * anything else. They are separate because the operator fixes each differently.
 */
export type ConnectionOutcome =
  | { ok: true; info: ConnectionInfo }
  | { ok: false; reason: "refused" | "unreachable" | "failed" };

/**
 * Asks the install what a pasted API token is. It uses fetch directly rather
 * than request(): a refused token must not send the console to the sign-in
 * screen (noteResponseStatus), and the browser session must not be sent along,
 * so the answer is about the token alone.
 */
export async function checkConnection(token: string): Promise<ConnectionOutcome> {
  let resp: Response;
  try {
    resp = await fetch(BASE + "/auth/connection", {
      headers: { Authorization: `Bearer ${token}` },
      credentials: "omit",
    });
  } catch {
    return { ok: false, reason: "unreachable" };
  }
  if (resp.status === 401 || resp.status === 403) return { ok: false, reason: "refused" };
  if (!resp.ok) return { ok: false, reason: "failed" };
  try {
    return { ok: true, info: (await resp.json()) as ConnectionInfo };
  } catch {
    return { ok: false, reason: "failed" };
  }
}
