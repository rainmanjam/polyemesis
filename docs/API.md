# HTTP API

Everything the web UI does, it does through this API. There is no private
back channel — if the UI can do it, so can you.

Base path: `/api/v1`. All responses are JSON except `/metrics`, which is
Prometheus exposition, and the download routes, which return files.

## Authentication

Two mechanisms, resolved in this order:

### 1. Bearer token (for scripts and automation)

```sh
curl -H "Authorization: Bearer pmk_..." https://host:8080/api/v1/status
```

Create tokens in the UI under **Settings → API tokens**, or via
`POST /auth/tokens`. They are stored as hashes — the value is shown **once**, at
creation, and cannot be recovered. Revoke individually with
`DELETE /auth/tokens/{id}`.

**A token cannot manage other tokens**, change the account password, upload or
delete media, complete an OAuth connect flow, export a debug bundle, or reach
any expert-mode route (`/destinations/{id}/expert`, its `preview` and
`dry-run`). Those are session-only: a leaked token should not be able to mint
replacements for itself, lock you out, write arbitrary bytes to the server's
disk, attach a platform account, take a copy of the server's own logs, or hand
FFmpeg an argument list.

The debug split is deliberate and worth stating: `GET /debug` and `PUT /debug`
stay token-reachable, so a dashboard can read capture state and an automation
can start or stop a recording. Only `POST /debug/export` — the step that mints
a file intended to leave the machine — needs a signed-in operator.

Bearer requests need no CSRF token — nothing attaches an `Authorization` header
on its own, so there is no cross-site request to forge.

#### Token scopes

Every token carries a scope, chosen when it is created:

| Scope | Reaches |
|---|---|
| `read` (default) | **Metadata, not content.** Every `GET` except the thirty-seven `GET`s among the forty refused routes below, plus `POST /version/check` and `POST /routing/compile` — the two POSTs that compute an answer and write nothing. Everything else is `403`. |
| `admin` | Everything a signed-in operator can do, minus the session-only routes above. |
| `mcp-read` | **The MCP endpoint only**, at the Read level. See [MCP.md](MCP.md). |
| `mcp-admin` | **The MCP endpoint only**, at every level switched on in the MCP settings. |
| `obs` | **`POST /obs/events` and nothing else**, not even a `GET`, `/ws`, `/events` or `/mcp`. It is the token you paste into the OBS script, whose settings OBS keeps in plain text. Whoever reads that file can make the OBS bridge do what it is configured to do: start its destinations, stop them (ending their YouTube broadcasts, if stopping is turned on) and apply scene rules. They can do nothing else. See [OBS-BRIDGE.md](OBS-BRIDGE.md). |

An `mcp-` token is accepted at `POST /mcp` and nowhere else. Every route in this
document, `/ws` and `/events` answer it exactly as they answer no token at all,
so a token minted for an AI assistant cannot be used as an API token, and an API
token (a Stream Deck's, a script's) is refused at `/mcp`. When an MCP tool runs,
it calls the routes in this document with the token's base tier, `read` or
`admin`, and the rules on this page apply to those calls unchanged.

The middleware also lets `HEAD` through, and no route in this API is registered
for it, so `HEAD` on any of them is `405` whatever scope you hold. Use `GET`.

```sh
curl -X POST -H "Content-Type: application/json" \
  -d '{"name":"prometheus","scope":"read"}' \
  https://host:8080/api/v1/auth/tokens
```

**Omitting `scope` mints a `read` token.** A client that has never heard of
scopes gets the credential that cannot change anything, which is the only
default that protects anyone who has not already read this page.

The rule is shaped by HTTP method rather than by a list of routes, and that is
deliberate: a route added to this API tomorrow is refused to `read` tokens by
construction, with no table anyone has to remember to update. The small
allowlist above is additive, so forgetting to extend it denies a request that
should have been allowed — never the reverse. `POST
/destinations/{id}/expert/dry-run` is deliberately *not* on it, despite writing
nothing to the database: it spawns FFmpeg with a caller-supplied argument list.

#### What the method rule cannot see

A rule about the HTTP verb cannot tell that one `GET`'s **response body is
itself a credential**, and it cannot tell that another `GET` **does real work**.
Both are handled explicitly, because both were real:

**Credentials are blanked or masked in the response.** For a `read` token — and
only for a `read` token — these come back empty or with the secret part
replaced by `[redacted]`, while the surrounding field is left readable:

| Route | Withheld from a `read` token |
|---|---|
| `GET /sources`, `GET /sources/{id}` | `token`, `publishUrls`, `legacyRtmpKey`, `ingest.srt.passphrase`, `ingest.rtmp.streamKey`, `ingest.pull.url` |
| `GET /settings` | the same `ingest.*` fields, `failover.backup.{srt.passphrase,rtmp.streamKey,pull.url}`, `mqtt.brokerUrl` |
| `GET /system` | the credential parts of `ingestUrl` — the SRT `passphrase` parameter, and a pull URL's `user:pass@` |
| `GET /settings` | also `automod.model.endpoint` — the sealed key table protects the key you typed there, not one pasted into the URL as `?api_key=` |
| `GET /destinations`, `GET /destinations/{id}` | `streamKey`, `backupStreamKey`, `extraInputArgs`, `extraOutputArgs`, and the userinfo in `url` / `backupUrl` (an Icecast mount's password) |
| `GET /playout` | `token` and all three `urls`, each of which embeds it |

`extraInputArgs` and `extraOutputArgs` are there because
`GET /destinations/{id}/expert` is refused to a `read` token for returning the
resolved FFmpeg argv with the stream key in it — and those two fields *are* that
argv, as you typed it. The same bytes cannot have two answers depending on which
route serves them.

A `kind: file` destination's `url` is a **filename**, not a URL, and it comes
back intact. Redacting it would delete a field that never held a credential.

**Values are blanked or masked, not removed** — so the document a `read` token
gets has the same shape as an admin's, and the JSON path of every redacted
field is the same for both. Note the
consequence for the fields tagged `omitempty`: `backupStreamKey`,
`legacyRtmpKey`, `extraInputArgs` and `extraOutputArgs` come back as the literal
string `[redacted]` rather than as `""`, because an empty string would make the
key vanish and change the shape of the document. A field that was genuinely
empty stays absent for everyone.

**A write carrying `[redacted]` in a credential field is refused**, with a `400`
that names the field. The placeholder is what a `read` token is shown instead
of the value, so a redacted document PUT back with an admin credential would
otherwise store the placeholder over the real key — and nothing would fail
until that key was needed. When you round-trip a document read with a `read`
token, drop the redacted fields (a destination or settings `PUT` keeps what
you leave out) or send the real values. This applies to a destination's
`streamKey`, `backupStreamKey`, `url`, `backupUrl`, `extraInputArgs` and
`extraOutputArgs`; to `ingest.{srt.passphrase,rtmp.streamKey,pull.url}` on a
source or in settings; and to `failover.backup.{srt.passphrase,rtmp.streamKey,pull.url}`,
`mqtt.brokerUrl` and `automod.model.endpoint` in settings.

The one place the shape does differ is `publishUrls` on `GET /sources`, which is
`null` for a `read` token. Each entry is a publish URL in which the token *is*
the address, so there is no masked form of it that is still a URL.

These responses carry `Vary: Authorization, Cookie` and
`Cache-Control: private, no-store`, because their body depends on who asked —
and a principal arrives in either header: a bearer in `Authorization`, the
signed-in operator in `Cookie`.

**Forty routes are refused outright**, for three different reasons. Masking
would have been wrong for the first two (expert mode's contract is that the
command shown is the command that runs) and pointless for the next six, which
are `403` because of what they *do*. The last twenty-seven are `403` because of what
`read` was decided to mean:

| Route | Why |
|---|---|
| `GET /destinations/{id}/expert` | returns the resolved FFmpeg argv, stream key and all |
| `POST /destinations/{id}/expert/preview` | the same argv |
| `GET /clipper/recordings/{id}/keyframes` | spawns `ffprobe`, once per timeline part |
| `GET /platforms/accounts/{id}/stats` | calls the platform; can refresh **and persist** an OAuth token |
| `GET /youtube/studio-events` | calls YouTube for every connected YouTube account (cached 15 minutes); lists Studio's upcoming events, never keys |
| `GET /platforms/accounts/{id}/youtube/events` | calls YouTube with the account's token; lists upcoming and active events (never keys) |
| `POST /platforms/accounts/{id}/youtube/events/{eventId}/auto-start` | writes to YouTube: turns an event's auto-start on. A `POST`, so the method rule already denies it; listed so the table matches the `readDenied` routes |
| `GET /platforms/accounts/{id}/youtube/streams` | calls YouTube with the account's token; lists the channel's reusable streams (never keys) |
| `GET /destinations/{id}/facebook/stream-health` | the same, for what Facebook sees arriving at its ingest |
| `POST /destinations/{id}/facebook/end-broadcast` | the same, to end the broadcast. A `POST`, so the method rule already denies it — it is listed because this table is read against the routes flagged `readDenied`, and a row missing from one side tells the reader nothing about which side is right |
| `GET /destinations/{id}/youtube-vertical` | the vertical half's stream id and its health, read from YouTube with the account's token. Paced to one YouTube call a minute per pair, and made only while one of the two halves is live (`live` in the response says which); the call is charged to the chat quota budget |
| `GET /metadata/broadcast-window` | the same, once per connected account |
| `GET /recordings/{id}/download` | the recording itself |
| `GET /recordings/stems/{name}/download` | a separated audio stem |
| `GET /recordings/{id}/chat` | the chat that arrived during the recording: every viewer's message, under their name |
| `GET /clips/{name}/download` | an exported clip |
| `GET /clipper/jobs/{id}/download` | the clipper's output |
| `GET /library/recordings/{id}/media/{file}` | a media file inside a library recording |
| `GET /clipper/recordings/{id}/transcript` | the verbatim transcript |
| `GET /library/recordings/{id}/transcript` | the same, by the library's route |
| `GET /library/recordings/{id}/transcript/export` | the same words again, as an SRT, WebVTT or JSON caption file |
| `GET /library/search` | hits carry the segment `text`, its `context` and the `speaker` |
| `GET /chat` | the chat overview carries the recent messages, not only each platform's connection state |
| `GET /chat/messages` | the chat scrollback: what each viewer wrote, under their name |
| `GET /chat/export` | the same scrollback, streamed for any window as JSON, CSV or NDJSON |
| `GET /chat/search` | hits are chat messages; iterating common words rebuilds the scrollback |
| `GET /chat/users` | everything one viewer has said |
| `GET /chat/users/notes` | the operator's private note and tags about a viewer: personal data, stored locally |
| `GET /chat/flags` | automod's review list carries each flagged message's text, under its author's name |
| `GET /chat/settings` | the room's chat rules, read from the platform with the moderator's token for the rules card |
| `GET /chat/mutes` | the viewers the operator has muted on X, by user id and name, with when each timed mute ends |
| `GET /chat/moderators` | the chat's moderators: on X the operator's moderators, by user id and name; on YouTube the chat's moderator roster, read with the owner's token (each read spends 50 of the day's YouTube quota units) |
| `GET /chat/twitch/{resource}` | Twitch's channel tools, read: the banned list, the unban appeals' text, the chatter names, the moderator and VIP lists, the blocked terms, the pinned message |
| `GET /analytics/live` | the live audience rows name the operator's connected channels. The counts alone are on the scrape (`polyemesis_platform_viewers`), which a `read` token may take |
| `GET /analytics/streams` | each past stream's broadcast title |
| `GET /analytics/streams/{id}` | the stream report names its top chatters |
| `GET /clipper/recordings/{id}/highlights` | each highlight suggestion carries a transcript excerpt: the words again |
| `GET /activity` | the viewer-activity feed names each viewer and carries what they wrote with a tip or a sub: chat content again |
| `GET /activity/sources` | which accounts' activity is flowing, with their account refs |
| `GET /clipper/templates` | the operator's saved short layouts, with the fonts directory's listing and whether this FFmpeg can draw text |

Chat is refused on the WebSocket as well: a `read` token may open `/ws`, and it
is sent every event type except `chat` (connection state and retractions still
arrive). The [events stream](EVENTS.md) gives the same answer: a `read` token
may open `GET /events` and is sent everything except the `chat` topic and the
audit alerts that `GET /timeline` does not show it.

`GET /library/search` is the one worth reading twice. It looks like a metadata
query and is not: iterating common words would rebuild whole
transcripts without ever requesting a route with `transcript` in its path. The
list is drawn from what the bytes are, not from what the URL says.

Listing still works. A `read` token sees recordings, clips, stems and sessions,
their durations, sizes and status, and whether a transcript exists — and
`GET /library` still returns the bare list of speaker labels, which is who
appears rather than what was said.

`GET /encoders` stays available, but `?redetect=` needs `admin`: it runs a test
encode per candidate encoder and rewrites the install's capability cache.

`/hls/*`, the dashboard's preview playlist, is **mounted at the root, not under
`/api/v1`**: `/hls/{source}/index.m3u8` for a given programme, and the bare
`/hls/index.m3u8` as an alias for the default one. It is now **session-only** — no
bearer of any scope. Requesting a playlist starts the on-demand preview encoder and
polling keeps it running, and hls.js in the console authenticates with the
session cookie anyway.

`GET /previews` sits in the same session-only group, and is mounted at the root
rather than under `/api/v1` because the preview it describes is. It answers
with one object per running source — the whole grid in one read:

```json
[{"id": 1, "name": "Main", "width": 1920, "height": 1080,
  "outputLive": true, "ingestLive": true, "onAir": "primary"},
 {"id": 2, "name": "Studio B", "width": 1080, "height": 1920,
  "outputLive": true, "ingestLive": false, "onAir": "slate"}]
```

`outputLive` is whether anything is reaching that programme's destinations —
the encoder, a backup, the slate or a playlist. `ingestLive` is whether the
operator's own encoder is arriving, and it only labels the tile: the second row
above is a programme that is broadcasting its slate because the input went
away, and reporting that as a dead tile would hide the thing actually going
out. `onAir` names the tier the picture comes from — `primary`, `backup`,
`slate`, `playlist`, or absent when the selector is not running. `width` and
`height` are the last measured ingest geometry and are absent until a probe
lands.

It exists because the WebSocket's status is **not** source-scoped: every engine
publishes onto the same feed, so a grid built on it redraws each tile from
whichever engine spoke last. This is the only route that answers "what is on
air on each programme" without one `GET /status?source=<id>` per source, and it
is much smaller than N of those — a tile needs a name, whether anything is
arriving, and what is on air.

**Tokens created before scopes existed are `admin`.** They could already do
everything, so the upgrade grandfathers them rather than silently narrowing a
credential some running script is holding — the failure would otherwise land as
a `403` inside unattended automation. Revoke and re-mint to narrow one.

### 2. Session cookie (what the browser uses)

`POST /auth/login` sets an `HttpOnly`, `SameSite=Lax` session cookie and a
readable `polyemesis_csrf` cookie. **Every state-changing request must echo that
value in the `X-CSRF-Token` header.** The value is derived from the session
(an HMAC of it under the server key), so it only works with the session cookie
it was issued alongside; the server checks the header against the session, not
against the `polyemesis_csrf` cookie, so a cookie planted by anything else that
can write cookies for the host authorises nothing. A browser holding a stale
value is sent the right one on its next authenticated request.

```sh
curl -c jar -X POST https://host:8080/api/v1/auth/login \
  -d '{"username":"admin","password":"..."}'

curl -b jar -X PUT https://host:8080/api/v1/settings \
  -H "X-CSRF-Token: $(grep polyemesis_csrf jar | awk '{print $7}')" \
  -d @settings.json
```

For anything scripted, use a Bearer token instead. It is simpler and it is what
tokens are for.

## Conventions

- `{id}` is an integer. A non-numeric one is `400`, not `404` — the route
  matched, the argument did not parse.
- A missing row is `404`. An invalid body or an unsatisfiable request is `400`
  with `{"error": "..."}` saying what is wrong, in language meant for the person
  looking at the screen.
- Lists return `[]`, never `null`.
- **`code` is the branch key on a refusal.** It exists so a client can tell one
  refusal from another without matching on the sentence — the sentences are
  written for a person and are translated into fifteen languages, so a
  comparison against one is a comparison that will eventually be false
  everywhere. An error that has nothing to branch on omits the field, and `code`
  absent means exactly that; it is not a category. Three exist today:

  | `code` | Status | Means |
  |---|---|---|
  | `no_source` | `503` | This install has no source yet, so there is no programme to act on. An **empty state**, not a fault: nothing is broken and only the operator can create one. |
  | `source_required` | `400` | There are several programmes and the request did not say which. The request was well formed; the choice was simply not made. Add `?source=<id>` — see the next bullet. |
  | `account_in_use` | `409` | Disconnecting this platform account would cut destinations loose. See below. |

  Reads answer normally on an install with no source — an empty status, an empty
  process list and no levels, which is the truth.

- **`?source=<id>` is how a request names the programme it acts on.** Sixteen
  routes are scoped to one source, and on an install with more than one they
  refuse until the choice is made:

  `GET /status`, `GET /source`, `PUT /source/annotations`, `GET /levels`,
  `POST /failover/source`, `POST /routing/compile`,
  `POST /routing/presets/{preset}`, `POST /routing/presets/{preset}/apply`,
  `GET /processes`,
  `GET /processes/{name}/logs`, `GET /clips`, `POST /clips`,
  `PUT /clips/buffer`, `GET /loudness`, `PUT /loudness` and `GET /ws`.

  **It is a query parameter on every one of them, whatever the method.** Eight
  are GETs with no body to put it in, and one of the POSTs takes a
  full-replacement routing document with no room for a field that is not a
  routing option — so one spelling serves every method rather than two. It is *not* the `source` field
  in the body of `POST /failover/source`: that one names a failover tier
  (`primary`, `backup`, `slate`, `auto`), the query parameter names the
  programme the switch happens on, and a request can carry both.

  ```sh
  curl -H "Authorization: Bearer $TOKEN" \
    "https://host:8080/api/v1/levels?source=2"
  ```

  Omitting it is correct on an install with one source, or none — the single
  programme is unambiguous, which is why every client written before this
  parameter existed keeps working. With two or more it is `400`:

  ```json
  {"error": "this install runs several programmes, so this request must say which one it is for: add \"?source=<id>\". Available: 1 (Main), 2 (Studio B).",
   "code": "source_required"}
  ```

  The refusal lists the ids and names, so a client that has never called
  `GET /sources` can still tell the operator what to pick. A value that is not
  a positive integer is the same `400` `source_required`, reading `"source"
  must be a source id.` followed by the same list. An id that parses but names
  a programme that is not running is `409` — `source 4 is not running, so there
  is nothing here to answer for it` — rather than a quiet fall back to the
  first programme, which is the whole reason the parameter exists.

- **`DELETE /platforms/accounts/{id}` refuses an unconfirmed disconnect while
  destinations are still on the account**, and answers:

  ```json
  {
    "error": "2 destinations are still on this connected account: Main YouTube, Backup. …",
    "code": "account_in_use",
    "destinations": [
      {"id": 3, "name": "Main YouTube", "platform": "youtube", "enabled": true,
       "broadcastId": "AbC123", "phase": "live", "broadcasting": true}
    ]
  }
  ```

  **This is the ordinary answer, not an edge case.** A destination blocks if it
  is `enabled` **or** mid-broadcast, and a normal install leaves its
  destinations enabled — so most disconnects get this back the first time. Send
  the same request again with a body of `{"confirm": true}` to proceed; nothing
  has been deleted when the `409` is returned.

  A confirmed disconnect answers `200` with `{"status": "disconnected"}`, the
  same `destinations` array, and a past-tense `warnings` entry. It is not
  reversible by reconnecting: the destinations' `account_id` is set to `NULL`,
  the reconnected account gets a new row id, and a destination that was
  mid-broadcast is left live with nothing able to end it — the remedy after that
  is the platform's own studio.

  An absent body means unconfirmed. A body that is present and malformed — or
  that misspells the field — is a `400`, so a client that meant to confirm is
  never read as one that did not.

  Every successful disconnect also carries a `warnings` entry saying the
  platform still lists the connection: polyemesis forgets the tokens and does
  not call the platform's revoke endpoint (Google's and Facebook's revoke every
  grant the login gave the app, not one account's). Remove the app in the
  platform's own connected-apps settings to revoke it fully.
- **`DELETE /platforms/credentials/{platform}` refuses an unconfirmed removal
  while accounts are still connected through that app**, with `409` and
  `{"error", "code": "creds_in_use", "accounts": [{"id", "accountName"}]}`.
  Removing the app does not disconnect them: each keeps working until its
  access token expires (a token issued with no expiry keeps working), and then
  cannot refresh. Send `{"confirm": true}` to remove the credentials anyway; it
  never deletes an account (that is `DELETE /platforms/accounts/{id}`, with its
  own guard). With no account on the app the bare `DELETE` answers `200` as
  before. Removing them also drops any sign-in begun with them that has not
  come back, and a device-code sign-in started with them answers `expired` at
  its next poll.
- **A start or stop schedule says what it acts on.** It names destinations in
  `destinationIds`, or sets `allDestinations: true` for every destination on
  this install — never neither and never both, or the answer is `400` naming
  `allDestinations`. An empty list used to mean every destination; upgraded
  schedules were set to `allDestinations: true`, and a client that omits the
  field keeps working: a new `start` with no list still means every
  destination, and an edit with no list keeps what the schedule already says.
  Only a new `stop` with nothing named, or an edit that empties a named stop, is
  refused. See [SCHEDULED-BROADCAST.md](SCHEDULED-BROADCAST.md).
- **A schedule whose `destinationIds` cannot be resolved is refused, not
  emptied.** A list that arrives with entries and resolves to nothing used to
  normalise to empty before validation saw it, and an empty list then meant
  every destination. A `stop` schedule that named three destinations fired
  against every broadcast on the box, and stopping a YouTube broadcast completes
  it permanently.

  So both the create and the update route compare the length before and after
  normalisation, and answer `400` when a non-empty list empties. `[null]` and
  `[0]` are the shapes that reach this: JSON `null` decodes to the zero id
  without error, and ids at or below zero are dropped.

  The refusal is qualified for playlist schedules, where an empty list means the
  playlist rather than everything — a `400` describing a consequence that could
  not have happened is its own defect.
- **An archive `quality` outside the supported range is refused.** The value
  reaches the encoder's rate control directly, and nothing downstream can see
  that a picture is bad: a high CRF encodes cleanly, copies every audio track
  bit-for-bit, decodes without error and shrinks enormously, so verification —
  which compares containers, streams and durations — passes it. With
  `replaceOriginal` set, the smaller file is then renamed over a bit-exact
  master. It is the only route in this API that destroys data it cannot
  reconstruct.

  **There are two bounds, and the same value can pass one and fail the other.**
  An archive written *alongside* the original is allowed some headroom, because
  the master survives whatever comes out. An archive with `replaceOriginal` set
  is held to the tighter one — destroying the master and adding a file are not
  the same act, and the API does not treat them as one. Both bounds depend on
  the codec and the chosen encoder rather than being a single number, so the
  refusal names the bound it applied.

  **On upgrade, a job already queued past the bound fails on its next attempt**
  rather than running — the error names the bound and the reason, because a
  queued job that starts failing after an upgrade with an opaque message is the
  worst version of this.
- **No response returns a secret it did not just create.** Stream keys, client
  secrets, API tokens and TLS private keys are never returned on a read, and
  webhook URLs come back masked — handing the masked form back on an update
  means "unchanged". The exception is the moment of creation: minting an API
  token or rotating a hook signing key returns the value once, because there is
  no other moment you could receive it. A source's publish token is readable on
  request by design — an operator has to paste it into an encoder and will come
  back to read it again.

## Routes

### Unauthenticated

| Method | Path | Notes |
|---|---|---|
| `GET` | `/setup` | Whether first-run setup is still needed |
| `POST` | `/setup` | Create the admin. Needs the one-time `setupCode`; `409` once an admin exists. Throttled per client address |
| `POST` | `/auth/login` | Throttled per client address |
| `GET` | `/health` | Three named checks. Not every failure is a `503` — see below |
| `GET` | `/tls/ca` | The generated CA, for trusting a self-signed instance |
| `GET` | `/playout/public` | Public player, when playout is published |
| `GET` | `/playout/poster.jpg` | Poster frame for the public player |
| `POST` | `/playout/beacon` | The public player's QoE beacon. `204`; see [QoE beacons](#qoe-beacons) |
| `GET` | `/playout/offline-clip` | The offline card's looping clip, when the operator chose one |
| `GET` | `/webhooks/x` | X's webhook check (CRC). Answers `{"response_token": "sha256=…"}` for `?crc_token=`; `400` for a missing or unusable token, `503` with no X client secret saved. Never throttled |
| `POST` | `/webhooks/x` | X's event deliveries (live chat). The credential is the `X-Twitter-Webhooks-Signature-OAuth2` HMAC over the raw body, keyed by the X client secret: `401` without a valid one, `413` over 1 MiB. Answers `200` once the event is queued (or already seen), `503` with `Retry-After` while chat is plausibly about to take it (so X can redeliver; `200` and dropped once the adapter has failed for good or been down over 10 minutes), and `429` only for repeated bad signatures from one address (a valid signature is never throttled) |
| `GET` | `/overlay/config` | A chat overlay's style and platforms. Needs its overlay key in `X-Overlay-Key` |
| `GET` | `/overlay/events` | A chat overlay's display stream (SSE), including the poll widget's `poll.display`. Needs its overlay key in `X-Overlay-Key` |

Both of these, and the media origin at `/playout/*`, sit outside every
authenticated group — a viewer has no account and never will — and are guarded
per request instead, because "is this stream published" is a setting an operator
flips at runtime while a route table is built once at startup.

**A bearer token gets no privilege here.** The request is judged on the viewer's
terms: an unpublished stream is `404` for everyone except the signed-in console
and an `admin` token, and a published-but-protected stream wants the playback
token in `?t=`, the `X-Playout-Token` header, the `polyemesis_playout` cookie or
an HTTP basic password. A `read` token is treated exactly as an anonymous
caller — the same status, the same body, the same headers. That is `read`
meaning metadata and not content: live media is content, and `Public: false` is
a decision about the resource that a role-level scope must not override.

#### What `/playout/public` tells the player

Past the gate, the view carries what the player page needs and nothing it
does not: `enabled`, `title`, `description`, `master`, `poster`, `viewers`,
and `variants` — each `{name, playlist, width?, height?, codec?}`, where
`codec` is `h264`, `hevc` or `av1` (absent when unknown) so the page can skip
a rung the browser cannot decode and fall back to an H.264 one. Segments are
MPEG-TS, so the page also treats AV1 as unplayable everywhere and HEVC as
unplayable on native HLS, which wants HEVC in fMP4. The master playlist
carries an RFC 8216 `CODECS` attribute only when the exact profile and level
are known -- from the ingest probe for the passthrough rung -- and omits it
otherwise (a rendition, whose level the encoder chooses) rather than guess.

| Field | Meaning |
|---|---|
| `state` | `live` (segments arriving), `ended` (a broadcast stopped within the last 12 hours) or `offline` |
| `endedAt` | When the stream was last on air; only with `state: "ended"` |
| `nextStartAt` | The earliest upcoming scheduled start across enabled start and playlist-start schedules. The instant only: no schedule name or target |
| `offline.message` | The operator's offline-card text |
| `offline.vodUrl` | A link to the latest VOD, `http(s)` only |
| `offline.clip` | `/playout/offline-clip` (under the API base path) when a clip is configured and playable. Like the poster it sits outside the media prefix the playback cookie is scoped to, so the page appends `?t=` |

None of it is visible without passing the gate: an unpublished stream is still
`404` and a protected one still `401`, so `ended` and `offline` say nothing a
`404` was hiding. The offline card is configured through `PUT /playout/publish`
with `offlineMessage` (≤ 500 characters), `vodUrl` (absolute `http`/`https`)
and `offlineClipJob` (the id of a finished clip export in MP4, MOV or WebM; `0`
for none). Buffer clips are MPEG-TS, which a browser's `<video>` does not play,
so they are not offered.

#### QoE beacons

`POST /api/v1/playout/beacon` is how the public player reports how playback
went. It is the one write an anonymous caller can make, and the rules are
written out because cross-platform analytics reads what it produces.

**Order of checks.** The gate first — `404` for an unpublished stream, `401`
without the playback token, exactly as `/playout/public` — then a rate limit
(`429` with `Retry-After`), then the body. A `429` can therefore never reveal
that a hidden stream exists. The page sends the token in `X-Playout-Token`
(the playback cookie is scoped to `/playout/` and does not reach `/api/v1`);
`?t=` and HTTP basic work too. The endpoint never sets the playback cookie.

**Body.** At most 2048 bytes, one JSON object, unknown fields refused, trailing
data refused. Schema version 1:

| Field | Type | Meaning |
|---|---|---|
| `v` | int | Schema version. Must be `1` |
| `sid` | string | Random per page load, 16–64 of `[A-Za-z0-9_-]`. Never stored past the session table's two-minute idle window; never a metric label |
| `seq` | int | Increases per beacon within a session, `0`–`1000000`. A repeat or lower `seq` is acknowledged and ignored, so a retried post cannot double-count |
| `kind` | string | `start`, `heartbeat` or `end` |
| `startupMs` | int? | From the player attempt that played to its first frame, `0`–`600000`. Counted once per session. Out of range is ignored, not refused: the page repeats it on every beacon |
| `rebufferCount` | int | Stalls after startup, **cumulative** for the session, `0`–`100000` |
| `rebufferMs` | int | Time stalled after startup, **cumulative**, `0`–`86400000` |
| `variant` | string? | The rung playing now. Must name a running rung; omitted when the player does not know (native HLS) |
| `latencyMs` | int? | Distance behind the live edge, `0`–`21600000` |
| `errors` | string[]? | Failure classes seen **since the previous beacon**, at most 8, each one of `network`, `manifest`, `media`, `decode`, `codec_unsupported`, `other` |

Counters are cumulative and the server takes the deltas per `sid`; a counter
that goes backwards is a new baseline, not a negative. A session the server
has forgotten -- idle for two minutes, cleared by a reset, or untracked while
the table was full -- is recognised by arriving with no row and `seq` above 1:
that beacon sets the baseline and adds nothing (its errors still count), so a
returning session is never counted twice. `errors` is a closed
enum on purpose — an hls.js error detail carries the fragment URL, and the
fragment URL carries the playback token, so there is no free-text field
anywhere in the schema.

**No PII.** No address, user agent, cookie or account is stored. The rate
limiter keys on the client address hashed with a per-process random salt, in
memory only, and forgets a key as soon as its bucket is full again.

**Answers.** `204` accepted (including an ignored repeat), `400` with a reason,
`401`/`404` from the gate, `429` limited, `503` when playout is not running.

**Where it goes.** Into the admin view's `status.analytics.qoe` (`GET
/playout`) and onto `/metrics` as the `polyemesis_playout_qoe_*` families; see
[MONITORING.md](MONITORING.md#public-player-qoe). `POST
/playout/analytics/reset` clears it with the viewer table, the refusal
counters included, so a scrape never pairs refusals from before a reset with
beacons from after it.

| `qoe` field | Meaning |
|---|---|
| `beacons` | Beacons accepted |
| `sessions` | Distinct sessions that reported |
| `startups`, `startupMs` | Sessions that reached a first frame, and their summed startup time |
| `rebuffers`, `rebufferMs` | Stalls after startup and their summed duration |
| `errors` | Count per error code |
| `untracked` | Beacons from sessions that arrived with the 10,000-session table full. Nothing else from them counts, not even errors: without a row a retry cannot be told from a new report |
| `startupHistogram` | Cumulative startup counts at or under 500, 1000, 2000, 3000, 5000 and 10000 ms, then +Inf (= `startups`) |
| `sessionsWithErrors` | Sessions that reported at least one error, each counted once |
| `active` | Sessions that beaconed within the idle window and have not sent `end` |
| `byVariant` | Active sessions by the rung they last reported |
| `latencyMsMedian` | Median latency of active sessions; absent when none reported one |

#### What `/health` actually reports

A healthy server answers `200` with exactly `{"status":"ok"}` and nothing
else. That body is byte-identical to what this route has always returned,
because existing monitors compare against that string and a richer happy path
would break them to say something none of them read.

Anything else answers with a `status` of `degraded` or `unhealthy` and a
`checks` array naming what failed:

```json
{"status": "degraded", "checks": [
  {"name": "database", "ok": true},
  {"name": "engine", "ok": true, "detail": "1 of 1 source(s) running"},
  {"name": "recordingDisk", "ok": false,
   "detail": "recording is halted by the free-space floor"}
]}
```

The three checks are always all three, in that order. `database` is a real
query, not a nil check — the failures it catches are a file that has gone away
and a volume unmounted under a running process. It also reports what the
server's own statements have been told about the storage: writes failing
because the volume is full or read-only (cleared by the next write that
succeeds), and a damaged database file (which stays reported until the server
restarts, because nothing the process does repairs it). Those two answer
`degraded` with a `200`, not `503`: a restart cannot add disk or mend a page,
and opening the database on boot writes, so a restart over a full disk would
take the programme off the air and not bring it back. `engine` fails when sources are
configured and not one engine is running, which is "nothing is being
published"; no sources at all is a fresh install and passes. It also fails,
as `degraded` with a `200`, when some sources have an engine and some do not
(`"1 of 2 source(s) running"`): the programme without one is publishing
nothing, and a restart would take the others off the air to retry it. `recordingDisk`
fails when the free-space floor has halted recording.

**Only `database` (when it cannot be read at all) and `engine` (when no engine at all is running) are fatal, and
only those make the status `503`.** A `recordingDisk` failure answers `200` with `"status": "degraded"`,
deliberately: a box that has stopped writing recordings is still broadcasting,
and taking it out of a load balancer over it would end the stream to fix the
files. The consequence for whoever wires up the monitoring is that **a full
recording volume is invisible to a check keyed on the HTTP status** — key on
the `status` field instead, and alert on `degraded` as well as on `unhealthy`.

#### First-run setup

`POST /setup` takes `{"username", "password", "setupCode"}`. `setupCode` is the
one-time code the server writes to `<dataDir>/setup-code` at startup while no
admin exists, and prints once in its startup banner; case, spaces and dashes
are ignored. See [INSTALL.md](INSTALL.md#the-first-run-setup-code).

| Status | When |
|---|---|
| `201` | The admin was created and signed in. The code is used up |
| `403` | The code is missing or wrong |
| `409` | An admin already exists |
| `503` | The server has no code to check against; restart it |

#### The two throttles

`POST /setup` and `POST /auth/login` are rate-limited per client address, and
both answer `429` with a `Retry-After` header carrying whole seconds. The
policy is the same for each: five free attempts, then a delay starting at two
seconds and doubling with every further one to a five-minute ceiling, and the
counter for an address is forgotten after an hour of quiet. An IPv6 client is
counted by its **/64**, since one host owns the whole block, and an
IPv4-mapped address (`::ffff:192.0.2.1`) counts as the IPv4 address.

Each throttle also has one budget that every address shares: 100 counted
attempts in a burst, then one more a second. It exists so that a pool of
addresses, each inside its own free allowance, cannot guess without limit. An
attempt is charged as it is let through, so requests in flight together cannot
overdraw it, and a correct password or completed setup gives its charge back. When
it is spent, the next attempt from any address gets a `429` with a
`Retry-After` of about a second. The bodies are
`{"error": "too many setup attempts, try again later"}` and `{"error": "too
many failed attempts, try again later"}`.

What they count differs, and the difference is the one that catches
provisioning scripts. `/auth/login` counts **failures**; a correct password
clears the counter immediately. `/setup` counts **every attempt**, incremented
before the body is read and cleared only when an admin is actually created — so
a `POST /setup` refused because an admin already exists still counts. A script
that re-runs its setup step idempotently meets a `429` on the seventh run and
waits two seconds, then four, and so on. Honour `Retry-After`, or call
`GET /setup` first and skip the POST when setup is no longer needed.

### Session and access

| Method | Path |
|---|---|
| `POST` | `/auth/logout` |
| `GET` | `/auth/me` |
| `GET` | `/auth/connection` |
| `POST` | `/auth/password` |
| `GET` `POST` | `/auth/tokens` |
| `DELETE` | `/auth/tokens/{id}` |
| `GET` `POST` | `/overlays` |
| `PUT` `DELETE` | `/overlays/{id}` |
| `POST` `DELETE` | `/overlays/{id}/key` |
| `GET` `PUT` | `/mcp/access` |
| `GET` | `/tour` |
| `POST` | `/tour/complete` |

**`POST /auth/logout` ends every browser session of the user, not only the
one that sent it.** It moves the user's token epoch, as a password change does,
so a copy of the session cookie stops working and the `/ws` and `/events`
sockets opened with it close. API tokens are not sessions and are untouched;
a Bearer-token call to this route signs nobody out.

`GET /auth/connection` answers for the token that made the request, and for no other:
`{name, prefix, scope, adminScope}`. It carries no secret, and a read token may call it.
`adminScope` is `true` for an admin token. An admin token can also stop destinations, so a
pairing client should say so when it is pasted. A status or meter plugin needs only a read token.

`/mcp/access` is the MCP switch and its levels: `{enabled, levels}`, where
`levels` holds any of `read`, `content` and `control`. It is session-only so
that no API token, an admin one included, can turn MCP on for itself. MCP is
off until somebody turns it on, and the first enable that names no levels turns
on `read` only. Every change is a `settings.changed` audit event naming the
setting before and after; turning on `control` is `critical`. See
[MCP.md](MCP.md#setup).

`/overlays` manages chat overlays and their keys, and needs a signed-in
session, like `/auth/tokens`: each overlay carries a credential. `POST
/overlays/{id}/key` rotates the key and `DELETE` revokes it; either ends open
overlays within seconds. The overlay key itself reaches only the two
`/overlay/*` routes above, and no other route accepts it. See
[OVERLAY.md](OVERLAY.md). Each overlay in `GET /overlays` carries `connected`,
how many display streams (an OBS browser source, a dock) have it open now, and
`lastSeen`, when one last did; `lastSeen` is absent for an overlay nothing has
opened since the server started.

`/tour` is the onboarding tour's "has this operator been offered it already",
kept on the server rather than in the browser so a second machine does not
re-offer it. `GET` returns `{"completed": bool, "completedAt": <unix, 0 if
never>}`; `POST /tour/complete` is idempotent — the first completion wins, and
dismissing the offer writes the same thing as finishing the tour. The `POST`
needs an `admin` token: it is a write to user state, and a read-only credential
does not get to change what another operator's console shows them.

### State and telemetry

| Method | Path | Notes |
|---|---|---|
| `GET` | `/status` | Everything the dashboard renders, in one object |

A YouTube destination that has a vertical half (#7) carries `youtubeVertical: {verticalId, pairingConfirmed}`, and its vertical row carries `verticalHalfOf`. Both come from the local pair table, so `/status` makes no YouTube call to fill them.
| `GET` | `/system` | Host, FFmpeg, build |
| `GET` | `/debug` | Debug-mode state: recording on/off, level, and how much is held |
| `PUT` | `/debug` | Start or stop recording, and optionally clear the buffer |
| `POST` | `/debug/export` | Session-only, and **audited**. Downloads the debug bundle; a token of any scope is refused |
| `GET` | `/stats` | System, bitrate, relay counters |
| `GET` | `/levels` | Current audio levels, and `feed`: `none`, `live` or `stale` (see below) |
| `GET` | `/source` | Probed track layout |
| `PUT` | `/source/annotations` | Label what each incoming track is |
| `GET` | `/version`, `POST` `/version/check` | |
| `GET` | `/upgrade/plan` | What an in-place upgrade would do on this install, and whether it can |
| `POST` | `/upgrade/stage`, `/upgrade/rollback` | Session-only. Staging writes the new binary; rollback restores the saved one |
| `GET` | `/processes`, `/processes/{name}/logs` | A child's own FFmpeg output |
| `GET` | `/timeline` | Stream history, newest first: failovers, destination and ingest transitions. `?limit=` defaults to 200, and anything but a positive integer is a `400`. The store keeps at most 1000 rows for 30 days. Each row is `{id, at, type, severity, title, detail?, process?, sourceId?}`. `process` names the supervised process whose log holds the detail (`dest:3`, `ingest`), when there is exactly one, and `sourceId` names the programme it belongs to. A destination deleted since the event names neither. Install-wide, so it takes no `?source=` |
| `GET` | `/metrics` | Prometheus exposition |
| `GET` | `/ws` | WebSocket: status, levels, logs, chat |
| `GET` | `/events` | The real-time events API, as Server-Sent Events: destination, ingest, failover, go-live and stop, recording, chat and alert events in the webhook envelope, numbered, with `Last-Event-ID` replay for 5 minutes. `?topics=` filters. A bearer token or the session cookie; no token in the query string. A `read` token is sent everything but `chat` and the audit alerts. Install-wide, so it takes no `?source=`. See [EVENTS.md](EVENTS.md) |

`POST /mcp` (outside `/api/v1`) is the [MCP server](MCP.md). It exists only
while MCP is switched on: until then every method answers the `404` an unknown
endpoint gets. It takes an `mcp-` token only, and every tool is a call to one of
the routes in this table, made with the token's base tier, so the scopes above
apply to it unchanged.

`/status`, `/source`, `/source/annotations`, `/levels`, `/processes`,
`/processes/{name}/logs` and `/ws` are programme-scoped: on an install with
more than one source each of them needs `?source=<id>` and answers `400`
`source_required` without it. See [Conventions](#conventions). `/stats` is not
— it describes the box, not a programme, and one install running three sources
used to have three samplers of the host disagreeing by a tick.

### Settings

| Method | Path |
|---|---|
| `GET` `PUT` | `/settings` |
| `GET` `POST` | `/recording` |
| `PUT` | `/settings/mqtt-password` |
| `PUT` | `/settings/automod-key` |
| `GET` | `/tls`, `/fonts` |
| `GET` | `/tls/acme-preflight` |

`GET /recording` answers the install-wide recording switch as
`{"enabled", "state", "halted", "reason", "installWide"}`. Recording is one switch for every
programme, so `installWide` is always true. `state` is `off` when `recording.enabled` is false;
`halted_disk` when it is on but the free-space floor has stopped the recorder (`reason` says why);
`recording` when an engine has its recorder child up; and `not_running` when it is on and the floor
is clear but no recorder is up, for example because no programme has an engine yet. A read token may call it.

`POST /recording` with `{"enabled": bool}` writes `recording.enabled` and nothing else, under the
settings store's lock, then reconciles the recorder the same way a settings save does, so the
recorder starts or stops now rather than at the next restart. It needs an admin token, and it
answers with the new state. A change raises the same `settings.changed` audit event a settings
save does, naming the `recording` section. A save made from a read taken before the toggle is refused as stale,
like any other settings change, because the toggle moves the settings version.

`PUT /settings` takes the whole blob. Read it, change what you want, write it
back — a partial object will clear what it omits.

**A save from a stale read is refused, not merged.** `GET /settings` carries a
`version`. Send it back unchanged in the `PUT` body, and if anyone has saved
the document since — another operator, the scheduler flipping the playlist,
`PUT /jobs/policy` — the save is refused with `409` and
`{"code": "settings_conflict"}`, and **nothing in it is stored**. Read again,
reapply your change, and save. The `PUT` response carries the new `version`, so
you can save twice in a row without reading in between. So does an error that
comes AFTER the document was stored -- the `503 no_source` for an ingest change
on an install with no source (the rest of the document is saved), a failed
ingest write-through, a failed reconcile: its body carries the `version` now
stored, and your next save should send that one, or it will conflict with
your own change. A body with no
`version` is not checked, which keeps older scripts working and also means they
still overwrite whatever was saved since they read. The console always sends
it.

**`ingest` is the default source's ingest, not a copy of it.** Once a source
exists, `GET /settings` serves that source's `ingest` block and `PUT /settings`
merges over it and writes it back to the source, so a document read and written
back unchanged changes nothing — including after the Sources page has changed
the mode. With no source, the blob's own block is served, and a change to it is
refused because there is nothing for it to configure.

`GET /tls/acme-preflight?hostname=…` reports what Let's Encrypt would need from
this host — a name it can issue for, a DNS record, port 80, a contact address —
and, in `acme` mode, what it said the last time it refused. Each check is
`pass`, `fail` or `unknown`; `unknown` is the honest answer where this process
cannot see far enough, and only `fail` clears `ready`. **It changes nothing.**
`config.yaml` is not writable by this service and this route does not pretend
otherwise: it tells you what to write. Omitting `hostname` checks
`tls.hostname`. See [TLS.md](TLS.md#switching-to-lets-encrypt).

The MQTT password has its own route because it is the one setting `GET
/settings` will not give back. Writing it through the blob would mean reading
the blob first, which would mean handing the password out to anything that can
read settings. **`/settings/automod-key` exists for the same reason** — the
model API key is sealed and never returned; `automod.model.hasApiKey` is all
the settings blob carries. Sending an empty key clears it.

`GET /fonts` lists the fonts available to a text overlay: the two weights of
Inter that ship embedded, plus anything you drop in `<data-directory>/fonts/`,
with the built-in ones marked. The route exists so the UI offers what this
install actually has rather than a hard-coded list a build or a data directory
could contradict.

### OBS bridge

| Method | Path |
|---|---|
| `GET` `PUT` | `/obs` |
| `PUT` | `/obs/password` |
| `POST` | `/obs/events` |

The OBS bridge starts and stops destinations when OBS starts and stops
streaming, and applies a routing preset when OBS switches scene. Setup, and
the two ways polyemesis learns about OBS, are in [OBS-BRIDGE.md](OBS-BRIDGE.md).

`GET /obs` answers `{"config": {...}, "status": {...}}`. `config` is what `PUT
/obs` stores: `enabled`, `connect`, `url`, `hasPassword`, `sourceId`,
`destinations`, `startOnStream`, `stopOnStream`, `stopAcknowledged`,
`stopGraceSeconds` and `scenes` (`[{scene, preset, opts?, destinations?}]`).
`status` is the live state: the obs-websocket `connection` (`state` is `off`,
`connecting`, `connected`, `unreachable`, `refused` or `incompatible`, with a
`detail` sentence), whether OBS is `streaming` (`null` until something has
said), the current `scene`, `stopPendingUntil` while a grace period runs, and
the last ten `lastActions` with one row per destination. A read token may call
it, and is sent `url` blanked.

`PUT /obs` replaces the whole configuration; a field you leave out is off. It is
refused with `400` when `stopOnStream` is set without `stopAcknowledged`. That
is the same warning `POST /destinations/stop-all` gives: stopping a YouTube
destination ends its broadcast for good. It is also refused when a destination
does not exist or is on another programme than `sourceId`, when `url` is not
`ws://` or `wss://`, or when `url` carries a user, a password or a query
string. `hasPassword` cannot be set this way. Admin scope.

`PUT /obs/password` with `{"password": "..."}` seals the obs-websocket
password, as `/settings/mqtt-password` does for the broker. `GET /obs` never
returns it, and an empty password clears it. Admin scope.

`POST /obs/events` is how the OBS script reports a fact:
`{"event": "stream.started"}`, `{"event": "stream.stopped"}` or `{"event":
"scene.changed", "scene": "Just Chatting"}`. It answers `202` once the fact is
accepted; what the bridge then did appears on `GET /obs` and as `obs.*` events
on `/events`. It answers `409` while the bridge is switched off and `400` for
anything else. An `obs` or `admin` token may call it.

### Sources

| Method | Path | Notes |
|---|---|---|
| `GET` `POST` | `/sources` | |
| `GET` `PUT` `DELETE` | `/sources/{id}` | Delete cascades to its destinations and renditions, and needs a confirming body |
| `POST` | `/sources/{id}/token` | Rotate. The old token keeps working for five minutes |

**`DELETE /sources/{id}` needs a body of `{"confirm": true, "destinations": N}`**,
where `N` is the `destinations` count `GET /sources` reports for that source.
The delete takes every destination and rendition on the programme with it,
their stream keys included, and ends any YouTube broadcast among them that is
in `testing` or `live` — permanently. Without the body, or with `"confirm":
false`, it answers `400`; with a count that no longer matches (a destination
was added or removed since it was read) it answers `409` and deletes nothing.
A source that does not exist is `404` whatever the body.

A successful delete answers `204`, or `200` with `{"warnings": [...]}` when
there is something to report: a scheduled platform event of one of its
destinations that could not be cancelled (named, so it can be removed in the
platform's studio), or a schedule that was switched off or narrowed because its
destinations went (see `DELETE /destinations/{id}`).

```sh
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"confirm": true, "destinations": 3}' "$POLYEMESIS_URL/api/v1/sources/2"
```

Send only stored fields on a `PUT`. Server-computed ones (`publishUrls`,
`publishing`, `tokenEnforced`) are rejected.

#### Stop on ingest loss

`ingest.autoStop` is a programme's safety net for any encoder (OBS with the
[bridge](OBS-BRIDGE.md) off or failing, vMix, a hardware encoder, an IRL
backpack over [SRTLA](SRTLA.md)): when the ingest has stopped arriving for a set
time, stop that programme's live destinations. It is **off by default**.

```json
{"ingest": {"autoStop": {"enabled": true, "waitSeconds": 120, "acknowledged": true}}}
```

- `waitSeconds` is how long the ingest must stay lost. `0` or absent means the
  default, **120**. The floor is **60** and the ceiling **3600**; anything else is
  a `400`. The floor is above every timer inside polyemesis that can look like a
  loss and recover: the ingest-lost alert's 20 seconds, the stall and disconnect
  windows of 5, and the 30 second ceiling on how long a dropped RTMP or pull ingest
  waits before it is restarted. A publisher that reconnects inside the wait stops
  nothing. A programme with failover on never acts sooner than its failover grace
  plus 30 seconds, so raising the grace later cannot make the fallback race the
  selector. The bounds are in `WIRE`/`limits.ts` for the console.
- `acknowledged` is required to turn it on, and the server answers `400` without it.
  Stopping a destination ends its YouTube broadcast permanently, which is what
  `POST /destinations/stop-all` makes every caller confirm. The OBS bridge's
  `stopAcknowledged` is consent to stop when OBS stops and is not this. Because a
  `PUT` merges over the stored row, a request that turns it on from off must itself
  carry `"acknowledged": true`; one given earlier does not carry over. The same
  holds for `PUT /settings`, which writes `ingest` through to the default
  programme. Switching it off **withdraws** the acknowledgement (the server stores
  `acknowledged: false` whenever `enabled` is false, on every write path), so no
  merge can switch it back on from an old one. The Sources page and the OBS bridge
  panel save it only through `AutoStopControl`; the Sources page's other saves
  leave `ingest.autoStop` out of the request.
- **A write that changes `ingest.autoStop` is checked against what it read.**
  `GET /sources/{id}` reports `autoStopInfo.version`; send it back on the `PUT`
  as the top-level `autoStopVersion`. A version that is not the stored one is a
  `409` and nothing is saved, so a control left open after another panel turned
  the setting off cannot turn it back on with its (valid) acknowledgement. A
  request that **turns it on** must carry the version (`400` without): read the
  source first. Editing the wait or turning it off may omit it. The console
  sends only the fields it changed, and `acknowledged` only when the box was
  ticked in that edit.
- `autoStopInfo.effectiveWaitSeconds` is the wait the engine really applies (the
  saved wait lifted by the floor, the failover grace and a pull source's
  reconnect delay), and `autoStopInfo.raisedBy` (`"failover"` or `"pull"`) says
  what lifted it, absent when nothing did. Computed with the engine's own rule.
- **Changing the wait restarts the clock.** Lowering it during an outage does not
  fire on the next sweep because of time counted against the old wait; the loss is
  measured from the change. **Pull sources** never act before their reconnect delay
  (`pull.reconnectDelayMaxSeconds`, up to 3600, default 30) plus 30 seconds: the
  floor above reasons about a listener's respawn backoff, and a pull source may
  legitimately wait that long between attempts. Like the failover clearance this can
  lift the effective wait above 3600; the saved value is untouched.

**Lost** means neither the primary nor the backup ingest is delivering. A slate or
playlist on air does not count as a stream, so a programme sitting on its slate with
no encoder is lost, the opposite of how the start hold treats them. A failover to
the backup is not a loss. The same sweep that raises `ingest.lost` judges it: the
primary from the byte count the alert watches, the backup from failover's own
sampling of it.

**It arms only on evidence.** It watches only after the ingest has arrived while at
least one of the programme's destinations was delivering media. A boot, an idle
programme and a destination that never received data never arm it. When the ingest
returns inside the wait the clock is cancelled, and when it fires it fires once,
disarms, and never restarts anything on recovery. It disarms before firing only
when **no** destination of the programme is switched on any more (stopped by hand,
deleted); destinations that are on but not carrying, for example every one in backoff
after the platform dropped a starved connection, do not disarm it, and the stop still
comes at the wait.

**What it stops.** The programme's destinations that are switched on and not failed
for good (carrying media, holding a delay buffer or waiting out a backoff), through the same
stop the Stop button and the OBS bridge use, and never a destination that has moved to
another programme. A destination with a [broadcast delay](BROADCAST-DELAY.md) is
stopped as a drain, not a cut: it finishes airing the delayed tail and then ends, so
the audience is not cut off from programme they have not yet seen. The ingest is
**re-checked when the stop runs**: the stop can queue behind a paced OBS start, and if
the encoder came back in the meantime nothing is stopped.

**What it records.** A log line, an [`ingest.autostopped`](EVENTS.md) event on
`/events`, and, when the OBS bridge drives that programme, an entry in
`GET /obs`'s `status.lastActions` with `via: "ingest"`. The `ingest.lost` alert has
already fired by then (at 20 seconds, critical). The stop itself raises one more, optional, alert: [`ingest.autostopped`](MONITORING.md#the-stream-conditions-and-what-trips-them) (critical), once per stop and only when a destination was actually stopped, so a stop the re-check skipped sends nothing. It reaches every alert rule that subscribes to it, or has an empty `events` list.

### Services

The platform registry: ingest servers, encoder ceilings and codecs for the
platforms polyemesis knows. Static — the same answer for every install — so
that an operator picks `Twitch` rather than typing an ingest URL.

Seeded from OBS Studio's `rtmp-services` data, and the response carries a
`provenance` string saying so; the ceilings are the platforms' published
figures, not ours.

Platforms that issue a per-channel ingest host (Kick) have an empty `servers`
list and a `note` explaining what to paste instead.

| Method | Path |
|---|---|
| `GET` | `/services` |

### Destinations

A destination that will probably not work is created anyway, with `warnings[]`
describing why — most commonly an RTMP URL with no application path, which the
far end refuses silently. Refusal stays with `Validate`; `warnings` is advice.

| Method | Path |
|---|---|
| `GET` `POST` | `/destinations` |
| `PUT` | `/destinations/order` |
| `GET` | `/destinations/stop-impact` |
| `POST` | `/destinations/start-all`, `/stop-all` |
| `POST` | `/destinations/delay/dump-all` |
| `GET` `PUT` `DELETE` | `/destinations/{id}` |
| `POST` | `/destinations/{id}/start`, `/stop`, `/restart` |
| `POST` | `/destinations/{id}/delay/dump` |
| `POST` | `/destinations/{id}/refresh-key` |
| `POST` | `/destinations/{id}/test-key` |
| `GET` `PUT` `DELETE` | `/destinations/{id}/expert` |
| `POST` | `/destinations/{id}/expert/preview`, `/dry-run` |
| `POST` | `/destinations/{id}/facebook/end-broadcast` |
| `GET` | `/destinations/{id}/facebook/stream-health` |
| `POST` | `/destinations/{id}/tracks/{track}/gain` |
| `GET` `PUT` | `/destinations/{id}/rollover` |
| `POST` | `/destinations/{id}/rollover/run` |
| `GET` | `/rollover/limits` |
| `POST` | `/destinations/{id}/youtube-vertical` |
| `GET` | `/destinations/{id}/youtube-vertical` |
| `POST` | `/destinations/{id}/youtube-vertical/confirm` |
| `GET` | `/recurring/occurrences` |
| `POST` | `/recurring/occurrences/{id}/skip` |
| `POST` | `/recurring/occurrences/{id}/title` |
| `GET` `PUT` `DELETE` | `/schedules/{id}/template` |
| `PUT` | `/schedules/{id}/template/thumbnail` |

`POST .../recurring/occurrences/{id}/skip` is refused with a `409` for a show whose
start has passed, and for a destination that is on air. Nothing is cancelled in
that case. A skip frees its look-ahead slot, so the next occurrence is created in
its place. See [RECURRING-EVENTS.md](RECURRING-EVENTS.md).

The planned-rollover routes (#19) read and set one destination's rollover
settings and its countdown, and run a rollover now. `GET /rollover/limits` is
the table of platform caps, each with its source and how well it is established.
`PUT` takes `enabled`, `marginMinutes` (5 to 120), `quietStart`, `quietEnd`,
`quietZone` and `obsScene`, and a bad value is refused with the reason. `POST
.../rollover/run` is refused with a 409 when the destination is not delivering,
the platform is countdown only, or a rollover ran in the last ten minutes. The
answer is 200 with `rolled over` once the rollover has finished, and 502 with the
redacted reason when the platform refuses it. See [ROLLOVER.md](ROLLOVER.md).

**`POST /destinations/{id}/test-key`** asks whether Twitch accepts a
destination's stream key, without going live. It takes no body. polyemesis sends
five seconds of a generated test picture and tone to the destination's own
server with `?bandwidthtest=true`, which Twitch documents as
[disabling live viewing of the stream](https://dev.twitch.tv/docs/video-broadcast/),
and answers `200` with `{"result": …}`, at most 20 seconds later:

| `result` | Meaning |
|---|---|
| `accepted` | The server let the stream in and kept the connection for the whole test |
| `rejected` | The server refused the stream, or closed the connection during it. A network drop mid-test looks the same |
| `could_not_connect` | No connection was made, or it timed out |

`accepted` is not proof the key is right: Twitch does not say whether it checks
keys in this mode, or how soon it drops a wrong one, so a wrong key could still
be reported `accepted`. Nor does it show which channel the key belongs to, that your upload can
carry your real bitrate, or that a later broadcast will work. The stream key is
in no response, log line or audit event.

| Status | When |
|---|---|
| `400` | Not an RTMP destination on the Twitch platform, its server is not a Twitch ingest, or it has no key |
| `403` | A read token. It needs the same access as `POST /destinations/{id}/start` |
| `404` | No such destination |
| `409` | This destination, or another holding the same key, is in use; or another test is running (one at a time) |
| `500` | FFmpeg could not run the test |

`POST /destinations/{id}/tracks/{track}/gain` sets one track's mute or gain on a
destination. The body takes `muted` (boolean), `gain` (a finite number above
zero), or both. A zero gain is refused: use `"muted": true`, which keeps the
track in the mix at level zero. A matrix mix takes a gain per cell, so `gain` is
refused there. The change is stored first and the destination is then reconciled.
The response is `{"applied": "live" | "restart", "reason"?: string, "destination": ...}`.
`live` means the running process took the level on its command channel. `restart`
means the level reaches the output through a (re)start, and `reason` says why: a
command was refused or timed out, the platform has no verified live path (Windows),
the change alters more than a level, or the destination is not running and the
level is stored for when it starts. A copy destination (`audio.copy`) passes its
audio through unchanged, so a level cannot apply: `409`, and nothing is stored.
`404` when the track is not in the destination's selection. If the reconcile after
the save fails, the answer is still `200` with the reconcile failure in `warnings`, because the
change was stored. Requests are serialised, so two tracks changed at once do not
overwrite each other. Admin scope; the destination's programme is the one asked.
The destination status carries the same outcome as `levelChange`
(`"applied live"` or `"applied by restart: <reason>"`).

`PUT /destinations/{id}` answers how the save took effect, with the same two
fields, read back after the reconcile rather than predicted. `applied` describes
the primary output, the one the audience watches. It is `live` when that FFmpeg
process kept running: a level went to it on the command channel (the only answer
with no `reason`), nothing it sends changed, or only its backup feed was started,
stopped or restarted (`reason` says which). Music rights switched on for a mix
the music track has already left is the second case. It is `restart` when the
save replaced that process, and `reason` says why. Both are absent when no
process was running to apply the change to (a disabled destination, one held
until the ingest is probed, or a delayed one whose buffer is still filling),
when the save stopped it, or when the reconcile failed, which is still reported
in `warnings` and `reconcileFailed`. A reconcile from elsewhere landing in the
same moment is folded into the answer: what it reports happened to the
destination, but this save alone is not guaranteed to have caused it.

List rows arrive wrapped as `{"destination": ..., "routing": ...}` so the UI
gets the compiled routing without a second round trip.

`GET /levels` returns `{levels, at, feed}`. `feed` says whether the reading is current, so a
dial can show NO FEED rather than a frozen bar. `none` means no reading has arrived in this run
of the engine. `live` means the newest reading is inside the window, which is the larger of
three meter intervals and one second. `stale` means readings arrived and have stopped.

`GET /destinations/stop-impact` previews a stop without making one. It answers
`{"destinations": n, "youtubeBroadcasts": m}`: how many destinations a stop would touch,
and how many YouTube broadcasts it would **end for good**. It reads the recorded phase and
makes no platform call. It takes the same `?source=` scope as `stop-all`, and a read token may
call it. `stop-all` still needs an admin token and `"confirm": true`.

With `?destination=<id>` the same route previews one destination's stop, which is what a
per-destination stop would end: `destinations` is 1 and `youtubeBroadcasts` is 0 or 1. An id that
names no destination is a `404`, and a malformed one a `400`, never a zero count: a zero would read
as a stop that ends nothing, over a row the caller never saw.
Add `?source=<id>` to scope it to a programme: a destination that is on another programme is
also a `404`, so a caller bound to one programme never gets a count for another's row.

`start-all` and `stop-all` take no id list. **With `?source=<id>` they act on
that programme's destinations only; without it, on every destination on the
install** — on a multi-source install too, so name the programme unless you
mean all of them. A `source` that is not a number or not a source on this
install is `400 source_required`, and an install with no source at all answers
`503 no_source`. Each row is driven through the same code as
`/destinations/{id}/start` and `/stop`, so the bulk control is exactly N presses
of the per-destination button and can never be more destructive than it.

**Broadcast delay ([BROADCAST-DELAY.md](BROADCAST-DELAY.md)).** A destination's
`delaySeconds` is 0 to 900. `POST /destinations/{id}/stop` on a delayed
destination lets its buffered tail air before it stops, and the answer carries
`drainingSeconds`. `POST /destinations/{id}/stop?now=true` cuts the tail
instead. It also cuts a tail that is already airing from an earlier stop, and
then the answer has `"cut": true`. `now` must be `true` or `false`; anything else is `400`.
`stop-all` and `DELETE` always cut. A YouTube destination whose `captionMode` is
`youtube_post` must have a `delaySeconds` of 30 or 60, and YouTube applies it as
the broadcast's delay: polyemesis does not hold that destination's output back,
and there is no tail to drain ([CAPTIONS.md](CAPTIONS.md)).

**`stop-all` needs a body of `{"confirm": true}`**, and answers `400` without
it — no body, an empty object, or `"confirm": false`. It ends live broadcasts
(below), and a dialog in the console is a confirmation a script or a replayed
request never sees. `start-all` takes no body.

**Dump ([BROADCAST-DELAY.md](BROADCAST-DELAY.md#dump)).**
`POST /destinations/{id}/delay/dump` drops the newest part of a delayed
destination's buffer and keeps it on the air. That programme never airs there.
The body is optional: `{"seconds": 10}` drops at least the newest 10 s of
programme, `"seconds": 0` drops everything since the last dump point, and no
`seconds` uses the destination's `delayDumpSeconds` (0 to 900, 0 meaning
"since the last dump point"). With `?source=<id>`, a destination on another
programme is a `404`. The cut is
at a keyframe, so a little more than asked for goes. `seconds` is 0 to 900;
anything else, or an unknown field, is `400`. The answer:

```json
{"id": 7, "name": "Twitch", "complete": true, "requestedSeconds": 10,
 "dumpedSeconds": 11.4, "clamped": false, "delayBeforeSeconds": 30,
 "delayAfterSeconds": 18.6, "configuredSeconds": 30, "restoresOnNextStart": true}
```

The delay stays shorter by `dumpedSeconds` until the destination next starts.
`clamped` is `true` when less could be dropped than asked, because a dump
never leaves less than 2 s plus one GOP of delay. `recovery` is `true` when no
IDR keyframe came for three GOPs and the stream resumed at another
random-access picture, and `forced` when no random-access picture came at all
and it resumed at the live edge. `complete` is `false` in the
rare case the next keyframe had not arrived when the answer was written. The
dump still completes, and the `destination.delay` event with reason `dumped`
carries the final figures. `409` when there is nothing to dump: the
destination has no delay, it is still filling or airing its tail, the buffer
holds no keyframe outside the margin, a dump is already waiting for its
keyframe, or the stream has no IDR keyframes (an open-GOP encoder setting).
`POST /destinations/delay/dump-all` dumps every enabled, delayed destination of
the programme named by `?source=`, or of the install without it, like
`stop-all`. It needs `{"confirm": true}` and takes the same optional `seconds`.
On an install with more than one programme and no `?source=`, it also needs
`"allProgrammes": true`, and answers `400` without it. It answers
`{"action": "dump", "results": [...]}` with one row per delayed
destination: the fields above plus `"outcome": "dumped"`, or `"skipped"` or
`"failed"` with a `message`. Undelayed destinations are not listed. Both routes
need an admin token. Each dump raises the `delay.dumped` audit alert
([MONITORING.md](MONITORING.md)).

**`presetId`** is the destination-preset id (an `id` from `GET /platforms/presets`)
the destination was created from, and is absent for one typed in by hand. It is
optional on `POST` and `PUT`. A `POST` or a `PUT` that **sets** it checks that the
catalogue has the preset and that the preset saves as the destination's
`platform` (every preset that is only a URL and a note saves as `custom`), and
answers `400` otherwise. A `PUT` that leaves it out keeps the stored value; one
that sends `"presetId": ""` clears it. It exists so the platform's own encoder
guidance can be found for Instagram, LinkedIn, Dailymotion, Owncast and Rumble,
whose destinations have `platform: "custom"`. It is advisory and gates nothing.
A stored id the catalogue no longer has is ignored, never an error.

**X chat access mode and broadcast language.** An X destination's `compliance.x` holds
`{"chatOption": 0-6, "locale": "en"}`, both optional. They are sent with the go-live as `chat_option` (a JSON
integer: 0 default, 1 chat off, 2 everyone, 3 verified accounts, 4 accounts the broadcaster follows, 5 the
broadcaster's subscribers, 6 accounts followed by an account the broadcaster follows) and `locale` (a language
tag such as `en` or `pt-BR`); an absent field is not sent, so X applies its own. A `chatOption` outside 0 to 6
or a `locale` that is not a language tag is `400`. A change while the X broadcast is live is `409`, because the
go-live has already carried them. A destination that is not X has the block removed on save, with a warning. Send `"compliance": {"x": null}` to clear it. It lives in the existing `compliance`
JSON, so there is no new column.

**X go-live announcement.** An X destination's `xGoLiveTweet` is `first` (the
default, also what an absent or empty value means), `every` or `never`. X posts
an announcement when a broadcast is published. Under `first` it does so on the
first go-live after the destination is switched on, and the broadcasts
polyemesis opens again after X ends one go live with `should_not_tweet`.
`lifecycle.renewed` is `true` on such a broadcast. Any other value is `400`. A
destination that is not X has the field removed on save, with a warning.
An X destination that is switched on but not yet live has `lifecycle.broadcastId`
empty and `lifecycle.pendingSource` set to its X stream source id: X creates the
broadcast only when it goes live, so there is no broadcast id to show until then. `lifecycle.goLiveAttemptMs` is when the go-live for that source was
first sent, kept while X's answer is unknown; polyemesis adopts a live broadcast on the source only if X created it
inside a window around that time (X's own clock, read from the `Date` header of X's answers, so a wrong
clock on the polyemesis host does not matter), so it never takes over or ends a broadcast it did not start.
`lifecycle.goLiveSentMs` is set while a go-live's outcome is unknown, and a reconnect leaves such a destination
alone. `lifecycle.terminal` is true for a fault that is not retried (an account X will not let go live, a token
without a scope); any other X fault that has used its budget is tried again every two minutes and clears on the
first success. `lifecycle.generation` is bookkeeping.
X Livestream is on by default (`POLYEMESIS_X_LIVESTREAM=0` switches it off). It was verified live on 2026-11-07, on staging against a real X account, in two runs: the destination linked to the account and the stream source was created through the API on save; the go-live published the broadcast with the configured title; the announcement setting `first` made X post and `never` made no post; chat read delivered 2 of 2 viewer messages over the webhook; and polyemesis ended both broadcasts. STILL UNVERIFIED live: chat send, chat moderation (delete, ban) and viewer stats, and the 200-versus-201, `created_at_ms` and `Date` header behaviour the lifecycle models from X's documentation.

**`DELETE /destinations/{id}` needs `{"confirm": true}` when the destination is
carrying a broadcast in `testing` or `live`** (its `lifecycle.phase`), and
answers `400` without it. Deleting that row ends the broadcast on the platform,
and a completed YouTube broadcast cannot return to live. Any other destination
deletes with no body, as before. A body that is sent is read strictly, so an
unknown field is `400` rather than ignored.

A delete also takes what referred to the destination by id. Its upcoming
scheduled platform events (recurring-template occurrences, and YouTube
pre-announcements) are cancelled first, while its account can still reach the
platform; a Facebook pre-announcement cannot be cancelled from here and is
named instead. Its id leaves every schedule: a schedule that still names other
destinations keeps them, and one that named only this one is **switched off**
(with the id left in place, never emptied into "every destination"). It leaves
the OBS bridge configuration too. The answer is `{"status": "deleted"}`, plus a
`warnings` array only when one of these is worth saying. Platform cleanup is
best-effort: a platform error never blocks the delete.

```sh
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"confirm": true}' "$POLYEMESIS_URL/api/v1/destinations/stop-all?source=2"
```

The answer is a list, never a boolean:

```json
{"action": "start", "results": [
  {"id": 3, "name": "YouTube main", "platform": "youtube",
   "outcome": "started", "state": "running"},
  {"id": 4, "name": "Backup RTMP", "platform": "custom",
   "outcome": "failed", "message": "connection refused"}
]}
```

`outcome` is one of `started`, `stopped`, `warned` (it happened and something
about it was not observed — today only the unreaped stop), `failed` (with
`message` saying why) or `skipped` (the caller went away before this row was
reached, so it was not touched). The status is `200` whenever every row was
reached, including when some of them failed: two refusals out of eight is not
"the request failed".

Starts are **paced** — a gap between one destination and the next, so a burst of
FFmpeg children and a burst of near-simultaneous connections to the same platform
do not arrive as one clap. It is a pacing choice about this box, not a limit
derived from any platform's published ceiling. Stops are not paced: tearing down
is local. A paced start of a long destination list is therefore a long request,
and the response is the finished record of what happened.

**`stop-all` ends every YouTube broadcast on the install, permanently.** Stop and
disable are one thing here — `/stop` clears `destinations.enabled`, and the
broadcast lifecycle coordinator ends the broadcast of any destination that is
disabled. A completed YouTube broadcast cannot return to live. Starting again
puts the video back on the wire but does not bring the broadcasts back; a new one
has to be created or announced. This is true of the per-destination `/stop` too —
the bulk route just does it to every row at once.

The two `facebook/` routes act on the live video recorded against THAT
destination rather than on the account, because one account can hold several
broadcasts at once and "end the broadcast" would otherwise be ambiguous in the
exact situation an operator reaches for it.

`end-broadcast` turns the live video into a VOD; the artefact survives, the
broadcast does not come back, and `ended: false` with no error is an ordinary
outcome meaning Facebook accepted the end and has not yet reported it took.
`stream-health` answers `200 {"supported": false, "reason": ...}` when the
destination has never gone live — Facebook is the only platform here that
publishes bitrate and frame rate at all, so its absence elsewhere is a fact
about the platform rather than a gap.

**A create, update or `refresh-key` may return `warnings`**, an array of
sentences meant to be shown to the operator. It is present only when something
was changed or omitted that they did not ask for, and it never accompanies an
error — the write succeeded, and this says what it did:

```json
{
  "destination": { "...": "..." },
  "warnings": [
    "Compliance settings were removed: kick has no compliance surface, so a
     privacy or COPPA declaration stored here would never be sent."
  ]
}
```

The cases that produce one today are a destination carrying settings its
platform cannot send (see [PLATFORMS.md](PLATFORMS.md#compliance-metadata)), and
a destination that asked for backup ingest and was not offered an endpoint.

**`refresh-key` writes only what the platform answered**: the ingest URL, the
stream key and the backup endpoint, onto the destination as it stands when the
platform has answered. A stop, rename or routing change made while it waited is
kept. If the destination was linked to a different account (or unlinked) while
the key was being fetched, nothing is saved and it answers `409`: the key
belongs to the account it was fetched with. Press it again to fetch one for the
account linked now.

**Destination fields added in 0.2.0:** `backupUrl` and `backupStreamKey` — the
platform's secondary ingest, stored when the broadcast was created and empty
when it offered none — `backupIngestWanted`, the operator's request for a
redundant feed, plus `facebook.scheduledFor` and `facebook.broadcastId`.

`backupIngestWanted` is top-level and NOT under `facebook`, which is a change
from earlier 0.2.0 pre-releases: it was `facebook.backupIngest`, and anything
scripting this endpoint against that name must be updated. There is no
compatibility alias, deliberately — the endpoint it gates was never
platform-scoped, and a field readable under two names is the ambiguity the move
exists to remove. Stored rows are migrated on first open; only clients that
write the field are affected.

**Status fields added in 0.2.0:** a destination's live status carries
`backupProcess` (the redundant feed's own process state, absent when there is
no backup), `backupError` (why a requested backup does not exist) and
`facebookBroadcastId` (the pre-announced broadcast, which the dashboard links
to). `backupProcess` is deliberately separate from `process`: a backup that has
been dead for an hour beside a healthy primary is the one state this must not
hide.

**Destination signals on the status (0.12.0):** four optional fields, each
absent while there is nothing to report.

| Field | Present when | Value |
|---|---|---|
| `restartStorm` | More than 5 respawns in the last 15 minutes, the threshold of `PolyemesisDestinationRestartStorm` | The respawn count in that window |
| `droppingFrames` | At least 1% of the frames in the last 10 seconds were dropped, by the destination's own FFmpeg or by the rendition that encodes its video | The frames dropped in that window |
| `accountHealth` | The connected account is not healthy | `expiring`, `refreshFailing` or `expired`. The state only: the refresh error stays on `GET /platforms/accounts` |
| `platformHealth` | YouTube rates the stream `bad`, or reports an error-severity configuration issue | `{"platform", "status", "issues"}`: YouTube's own status word and its issue codes |

`platformHealth` is read through the destination's connected account, read-only,
at most once every 5 minutes per destination, and only while the destination is
delivering. Twitch has no stream-health API, so a Twitch destination never
carries the field. The Stream Deck plugin reads all four; see
[STREAM-DECK.md](STREAM-DECK.md#what-the-faces-mean).

**Expert mode splices arbitrary arguments into an FFmpeg command line.** Treat
access to it as equivalent to shell access. Its five routes are session-only;
an API token of any scope gets `403`. Arguments that open a file on the server
are refused outright, whatever is acknowledged: `-progress`, `-vstats`,
`-vstats_file`, `-pass`, `-passlogfile`, `-dump_attachment`, `-attach`,
`-sdp_file`, `-stats_*`, `-fpre`, `-filter_script`, `-filter_complex_script`,
the HLS/segment file options, `-i`, nested option lists (`-format_opts`,
`-protocol_opts`, ...), any `-f` other than a streaming format (`flv`, `mpegts`,
`matroska`, `webm`, `mp4`, `mov`, `nut`, `rtp`, `rtp_mpegts`, `rtsp`, `ogg`,
`adts`, `null` for output; `mpegts` for input), any key in `-x264-params`,
`-x264opts`, `-x265-params`, `-svtav1-params` or `-aom-params` outside an
allowlist of rate-control, GOP, quality and colour keys (so `stats=`, `pass=`,
`dump-yuv=` and their negated or aliased forms are refused), and
any bare token that FFmpeg would take as a second output.
Filter graphs may use only filters on an allowlist of ones whose options name
no file (`scale`, `fps`, `volume`, `aresample`, `overlay`, ...); any other
filter, and the `/option=` form that loads a value from a file, is refused. Options
themselves are an allowlist too: an option is accepted only if it is in the
table generated from FFmpeg's own option list
(`scripts/gen-expert-ffmpeg-options.sh`) and its help names no file, path, URL,
log, dump or stats. Anything else is refused rather than guessed at. `dry-run` tells you whether the result would start, without starting it.

### Routing and renditions

| Method | Path |
|---|---|
| `POST` | `/routing/compile` |
| `GET` | `/routing/presets`, `POST` `/routing/presets/{preset}`, `POST` `/routing/presets/{preset}/apply` |
| `GET` `POST` | `/renditions` |
| `GET` | `/renditions/presets` |
| `GET` `PUT` `DELETE` | `/renditions/{id}` |
| `POST` | `/renditions/{id}/restart` |
| `GET` | `/renditions/{id}/concerns` |
| `GET` | `/encoders` |

`GET /renditions/{id}/concerns?platform=<id>[&preset=<presetId>]` compares a
rendition against that platform's published figures and returns one
entry per concern, each carrying the `detail`, the documentation `source` and the
date it was `checked`. An unknown or empty platform is an empty list, not an
error: a custom RTMP destination has nothing published to be outside of, and the
console asks the same question either way. The optional `preset` is a
destination's `presetId`: it is tried first and finds the figures for a platform
that saves as `custom` (`platform=custom&preset=instagram`). A preset that saves
as a different platform than `platform`, or one the catalogue does not have, is
ignored and the platform's own figures are used.

`DELETE /renditions/{id}` answers `{"status", "destinations",
"enabledDestinations", "playoutVariants", "enabledPlayoutVariants"}` and a
`warning` when anything named the rendition: destinations fall back to
passthrough, and a public playout rung that named it is left as it is and will
not start until another rendition is picked for it on the Playout page.

The comparison lives here rather than in the browser on purpose. Its whole value
is that it reads researched, dated figures out of one committed file, and a
second copy in TypeScript would drift from that file exactly as hand-copied
numbers on the marketing site once did — which is why a guard now asserts those
against `platforms.go` too. The console asks; it does not derive.

`POST /routing/compile` returns the filter graph a profile would produce,
without saving anything. Useful for understanding what a selection actually
does. The body wraps the profile — the same object a destination's `routing`
holds — under `"profile"`, and the answer echoes it back with defaults applied
beside the compiled result:

```json
{"profile": {"mode": "simple", "tracks": [{"track": 0, "enabled": true, "gain": 1.0}]}}
```

```json
{"routing": {...}, "profile": {...}}
```

A profile that does not compile is `400` with `error` and the `profile` as
understood, so a caller can see which field it was read as.

It and `POST /routing/presets/{preset}` are programme-scoped and need
`?source=<id>` on a multi-source install — see [Conventions](#conventions).
`POST /routing/presets/{preset}` **compiles** a preset against the programme's
ingest and answers `{profile, routing}`. It saves nothing and restarts
nothing. The routing editor puts that profile in a draft, and Save is a
`PUT /destinations/{id}`. Without a body the compile uses the same role-derived
pickers as apply (below). `GET /routing/presets` serves them as `roleDefaults`,
beside the generic `defaults`, for the programme named by `?source=<id>` (or the
only programme of a single-source install; absent when several make that
ambiguous).
The routing editor is where the scoping was written: with programme 2 open, a
debounced track-label edit rewrote programme 1's ingest and restarted its live
destinations, and the compile preview beside it was reading the same default
engine — so the page showed a plausible answer for the wrong saved state.

#### Applying a routing preset

`POST /routing/presets/{preset}/apply?source=<id>` applies a preset: it saves
the preset on every destination of the programme and reconciles once. This is
the route for a client with no routing editor of its own. The Stream Deck's
Routing preset key and the MCP tool `apply_routing_preset` both use it. An
admin API token can call it; a read token gets `403`.

It follows the same rules as `PUT /destinations/{id}`. A destination whose mix
changes only in levels gets the change live. A destination whose audio graph
changes restarts. A destination the change does not touch keeps running.

Unlike a PUT, it writes only the two mixes (`profile` and `vodProfile`), never
the whole row. Each destination is read again inside one database transaction,
so a stop, a start, a rename or a key refresh that lands while the preset is
being applied is kept. Writing the row back whole would revert it, and the
reconcile would then start a destination that was just stopped.

| Query | Default | |
|---|---|---|
| `source` | the only programme | Required on a multi-source install, as for every programme-scoped route. |
| `mix` | `live` | `vod` replaces the second (VOD) mix instead, on destinations that have one. |
| `destination` | every destination of the programme | One destination id, which must be on this programme. |
| `dryRun` | `false` | `true` checks everything and answers the new mixes without saving them. |

The body is optional, and when present it is a full-replacement `PresetOpts`,
as for `POST /routing/presets/{preset}`. Without a body, the track pickers follow
the programme's track roles: music on the track marked `music`, the mic on the
track marked `mic` or else `commentary`, and the clean feed on the track marked
`clean`. The routing editor's pickers follow the same rule, and the catalogue
defaults apply only where no track has the role.

What it keeps, and what it skips:

- **Mutes and music guards.** A track the stored mix mutes stays muted. A role
  the stored mix excludes (`excludeRoles`, the music guard) stays excluded.
  This holds on either mix. The routing editor's preset review lets an operator
  remove a guard and see it go. This route never removes one.
- **Audio copy.** A destination that copies its audio has no mix to replace,
  so it is skipped.
- **No second mix.** With `mix=vod`, a destination with no second mix is
  skipped. The route does not add a second audio track.
- **Deleted meanwhile.** A destination deleted while the preset is being
  applied is skipped.
- **A narrowed request.** With `destination=` set, a destination that would be
  skipped is refused with `409` instead, and one deleted meanwhile with `404`.

Every destination is checked before any is written, and the writes are one
transaction: all of them are saved, or none. The check is the row's own
validation, which the store runs on save, plus a compile against the
programme's tracks. If one destination cannot take the preset, the request is
refused with `400`, the refused rows are listed, and nothing is saved. A common
case is a kept music guard that would leave a destination silent:

```json
{"error": "the mic-only preset was not applied: \"Archive\" cannot take it, so nothing was changed on any destination",
 "results": [{"id": 4, "name": "Archive", "platform": "custom", "outcome": "refused",
              "message": "routing profile selects no audio: every selected track is excluded by this destination's role policy"}]}
```

On success the answer has one row per destination:

```json
{"preset": "everything", "mix": "live",
 "results": [
   {"id": 1, "name": "YouTube", "platform": "youtube", "outcome": "saved",
    "applied": "restart",
    "reason": "the change alters more than a level, so the destination was restarted with it",
    "profile": {...}},
   {"id": 2, "name": "Twitch", "platform": "twitch", "outcome": "saved",
    "applied": "live", "reason": "nothing this destination sends changed, so it kept running",
    "kept": {"muted": [1], "excluded": ["music"]}, "profile": {...}},
   {"id": 3, "name": "Archive", "platform": "custom", "outcome": "skipped",
    "message": "this destination passes its audio through unchanged (audio copy), so it has no mix for a preset to replace"}]}
```

| `outcome` | Meaning |
|---|---|
| `saved` | The preset is stored. `applied` and `reason` mean what they mean on `PUT /destinations/{id}`. Both are absent when nothing was running to apply it to, as for a stopped destination, which keeps the preset for its next start. |
| `ready` | Only with `dryRun=true`: the preset passed the check, and `profile` is what would be stored. |
| `skipped` | Not changed. `message` says why. |

The one partial failure left is the reconcile after the commit. If it fails,
the presets are saved but the running pipeline was not updated to match. No row
then carries `applied`, and the answer has `warnings` and
`reconcileFailed: true`, as on every mutation.

### Failover

| Method | Path | Notes |
|---|---|---|
| `POST` | `/failover/source` | `{"source": "primary\|backup\|slate\|auto"}` |
| `GET` | `/failover/playlist` | The slate playlist's current item and its position |

`auto` clears a manual pin and returns control to the detector. `400` when
failover is off — there is no tier to switch.

**The body's `source` and the query string's `?source=` are different things**,
and a multi-source install sends both: `?source=<id>` names the programme, the
body names the tier within it. Putting Studio B on its slate is
`POST /failover/source?source=2` with `{"source": "slate"}`. See
[Conventions](#conventions).

### Playout

| Method | Path |
|---|---|
| `GET` | `/playout` |
| `PUT` | `/playout/publish` |
| `POST` | `/playout/token`, `/playout/analytics/reset` |

### Media uploads

| Method | Path |
|---|---|
| `POST` | `/media`, `/media/{name}/verify` |
| `GET` | `/media` |
| `DELETE` | `/media/{name}` |

`POST /media` takes `multipart/form-data` with the file in a part named `file`.
It streams to disk rather than buffering, so a multi-gigabyte upload is not an
allocation.

**The filename you send is a hint and is discarded.** The server chooses the
stored name, with a random suffix, because this is the only endpoint where a
caller supplies both the bytes and something path-shaped. The response carries
the name it chose and a `pullUrl` ready to paste into a pull source.

Uploads are stored under `<data-directory>/uploads/`, which retention never
sweeps — a policy written about footage the server captured must not delete a
file an operator deliberately put there. Every file carries an `origin` of
`uploaded`, `recorded` or `clip`, derived from which store it came out of rather
than stored beside it.

`POST /media/{name}/verify` queues a **re-inspection** of a file already on
disk. It answers `201` with the queued job, or `200` when an identical re-check
was already queued or running, `404` when no such upload exists and `503` when
this build has no job queue. The inspection itself happens in the queue, under
the resource policy, because it is an FFprobe against a file that may be several
gigabytes on a box that is also encoding a broadcast — nothing waits on the
answer, so nothing holds a request open for it.

It exists because `verified: false` used to be a dead end. An upload the server
never managed to inspect — the probe runs while the request is open, so a
dropped connection cuts it short — could only be re-inspected by sending the
bytes a second time, which is no remedy at all for a file the operator no longer
has a local copy of.

**It records only what it establishes.** An inspection that concludes writes
`verified` or `refused`, replacing whatever was recorded before, so a file that
passes on the second look stops being refused. An inspection that *cannot run* —
no FFprobe, a file that has since been deleted, a probe cut short — writes
**nothing at all**, and the job fails saying so. `outcome` never moves to
`unverified` because of this endpoint, and a file with no record keeps having no
record: "nobody has read this" and "this server could not read it just now" are
different claims, and every install has uploads predating verdicts entirely.

`POST /media`, `POST /media/{name}/verify` and `DELETE /media/{name}` are
**session-only**: a browser session reaches them and **an API token does not**.
Writing arbitrary bytes to the server's disk is not something a leaked
automation credential should reach, and neither is rewriting the server's
conclusions about bytes already there — `PUT /settings` refuses a playlist item
or pull source naming an upload that is anything but verified or unrecorded, so
the verdict is a gate and not a label. `GET /media` is not restricted — a token
can list what is stored, which is the half of this endpoint automation actually
wants.

Until this was fixed, the sentence above was the only thing enforcing it: the
routes were in the ordinary authenticated group, and a token-only `POST`
succeeded. They now sit in a session-only router group, which is what makes the
statement checkable rather than aspirational.

Refusals worth knowing: `413` over the size limit, `507` when the volume lacks
room — checked *before* the write, because a filled disk takes the database and
the HLS preview with it — and `400` for an empty file. None of them leaves a
partial file behind.

### Automod

| Method | Path |
|---|---|
| `GET` | `/automod/matrix` |
| `GET` | `/automod/stats` |
| `POST` | `/automod/test` |
| `POST` | `/automod/explain` |

Automod's *configuration* lives inside `/settings` — the matrix, the rules and
the model options all round-trip through that blob. Only a few things need
routes of their own.

`GET /automod/matrix` renders every cell with an `available` flag and, where it
is false, a `reason`. **Availability is derived from what each platform can
actually do and is never stored**: a switch offering an action a platform cannot
perform fails silently, and the operator believes that channel is protected. The
response also carries the `actions`, `checkers` and `platforms` vocabularies, so
a client builds its table from the server's list rather than a second copy free
to drift.

`GET /automod/stats` reports model spend and health — calls this hour against
the ceiling, failures, and the last error. The top-level numbers are the
primary model checker's; `primary` and `secondary` carry each checker's own,
with `fallbacks`, `failedOpen` and `lastDecidedBy` beside them.

`POST /automod/explain` is the test box for the recommended-protection pack:
`{text, authorName?, platform?, protect?, emoteCount?}` returns each detector
that fired (`detector`, `category`, `tier`, `form`, `reason`, `hold`, `action`,
`act`), whether the message would be held off the overlay, and the detectors that
depend on what the author sent recently and so cannot be answered for one message
(`windowed`). **Offline and stateless**: it records nothing in any window, makes
no network call and logs no text, and a detection names its detector, never the
matched value. `text` is bounded at 2,000 characters; `protect` names accounts to
treat as protected for this one test. It is **session-only**, like `/automod/test`: it answers from
your rule names and pack policy, so no API token can call it. `protection` says
whether the pack is on in the live engine (it is not yet), `held` is what chat
would do, `wouldHoldIfOn` is what it would do with the pack on, and a detection
with `live: false` is the pack's, shown for that second case.

`POST /automod/test` is the Test button. It sends three synthetic messages to
the connection in the body (`checker`, `protocol`, `preset`, `endpoint`,
`model`, `timeoutSeconds`, `minConfidence`, `instruction`) and, on a pass,
records the pass a checker needs before it can be enabled. **Session only**: no
API token can run it. The stored key is sent only to the endpoint it is bound
to; to test another address, put its key in `key`. `PUT /settings/automod-key`
takes `{"key", "checker"}`, where `checker` is `primary` (the default) or
`secondary`. See [AUTOMOD.md](AUTOMOD.md#the-model-tier).

A `PUT /settings` that arms a cell whose checker is not configured (no enabled
rule, or the model off or without an endpoint) is a 400 that names the cell.
`summary` counts only the cells that can fire. See
[AUTOMOD.md](AUTOMOD.md#through-the-api).

### Recordings, library, clipper

| Method | Path |
|---|---|
| `GET` | `/recordings`, `/recordings/usage`, `/recordings/stems` |
| `DELETE` | `/recordings/{id}` |
| `GET` | `/recordings/{id}/download`, `/recordings/stems/{name}/download` |
| `GET` | `/recordings/{id}/chat` — the chat saved with a recording, as `json` or `vtt` |
| `GET` | `/library`, `/library/search` |
| `POST` | `/library/sessions`, `/library/sessions/regroup` |
| `GET` `PUT` `DELETE` | `/library/sessions/{id}` |
| `GET` `PUT` | `/library/recordings/{id}` |
| `GET` `DELETE` | `/library/recordings/{id}/transcript` |
| `GET` | `/library/recordings/{id}/transcript/export` |
| `PUT` | `/library/recordings/{id}/speaker` |
| `POST` | `/library/recordings/{id}/jobs/{kind}` |
| `GET` | `/library/recordings/{id}/media/{file}` |
| `POST` | `/library/recordings/{id}/offload/retry` |
| `GET` | `/clipper/recordings/{id}`, `/keyframes`, `/transcript` |
| `POST` | `/clipper/recordings/{id}/plan`, `/export` |
| `GET` | `/clipper/jobs/{id}/download` |
| `POST` | `/clipper/recordings/{id}/highlights/scan` |
| `GET` | `/clipper/recordings/{id}/highlights` |
| `POST` | `/clipper/highlights/{id}/accept`, `/clipper/highlights/{id}/dismiss` |
| `GET` `POST` | `/clipper/templates` |
| `DELETE` | `/clipper/templates/{id}` |

### Clip publishing

| Method | Path |
|---|---|
| `GET` | `/publish/targets` |
| `POST` | `/publish/prepare` |
| `POST` | `/publish` |
| `GET` | `/publish/{id}` |

Publishing a finished clip export (or a vertical short) to YouTube Shorts or
TikTok is **console-click only**. Every route above is **session-only**: no API
token of any scope reaches it, and there is no MCP tool for it. See
[CLIP-PUBLISHING](CLIP-PUBLISHING.md) for the flow, the privacy rules and the
manual live-test steps.

`GET /publish/targets?clip={exportJobId}` lists the platforms (`youtube`, `tiktok`, `x`), each with
its connected accounts (`needsReconnect` and a `connectPath` where the grant
cannot post), its privacy options (`forced` for TikTok) and whether it is
`enabled` (`x` is not, and says why in `gatedReason`). It also carries the form's
`prefill` taken from the clip and the clip's existing `publications`.

`POST /publish/prepare` validates a form and answers with a one-time
`confirmToken` for exactly that form (clip, platform, account, title,
description, tags, privacy) and the signed-in person, good for ten minutes. It
sends nothing to any platform.

`POST /publish` is the click. It needs the same form plus that `confirmToken`;
without a matching, unspent token it answers `403` `confirm_required` and queues
nothing. It answers `202` with the publication when it queued a job, and `200`
with the existing publication when the clip is already posted to that account or
a job is already working on it, so a second click never posts twice. A failed
publication is re-armed by a new prepare and publish, not by the jobs page:
`POST /jobs/{id}/retry` answers `409` `publish_needs_click` for this kind.

`GET /publish/{id}` is the publication: `state` (`confirmed`, `uploading`,
`posted`, `failed`), the platform's `platformPostId` and `postUrl` once posted,
`actualPrivacy` as the platform reports it, and for a failure a `reason`
(`cause` plus the `line` it rests on). `job` carries the queue's progress and
the governor's `reason` when the upload is waiting for a broadcast to end.

Every download route is confined to the data directory. A name that escapes it
is refused, not served.

**Each Library recording carries an `offload` field** when a storage target has
seen it: one entry per target with its `state` (`pending`, `uploading`,
`verified`, `failed`, `stuck`), `attempts` and `lastError`. Offload copies and
never moves or deletes the local file. See [STORAGE.md](STORAGE.md).

**Vertical shorts.** `/plan` and `/export` take an optional `vertical` object,
and with it the export is a 9:16 short: 1080x1920 H.264 (yuv420p) with one
stereo AAC track, in MP4. Its file name carries the layout and a digest of its
settings (`…-vertical-stacked-1a2b3c4d.mp4`), and a name already on disk or
held by a queued export gets `-2`, `-3`, so shorts of one span in different
layouts, or the same short queued twice, are separate files; a short is never
published over an existing file.
`layout` is `center` (a 9:16 crop; `focus` 0..1 pans it, default 0.5),
`stacked` (`face` is the face-cam box and `game` the gameplay box, each
`{x, y, w, h}` as fractions of the source frame; `faceShare` 0.2..0.6 is the
face panel's share of the height, default 0.4; `faceBottom` puts it under the
gameplay) or `blur` (the whole frame fitted across the width over a blurred
copy of itself). Crops are never smaller than 2 px or odd, whatever the source:
a box that would be smaller on a tiny master is rounded UP to 2 px rather than
refused.
`captions: {enabled, style}` burns the transcript over the clip's span into
the picture: the words come from the stored transcript, never from the
request, and follow the chosen tracks. A recording with a gap keeps each
caption on its own picture, the short is the length of the picture it
contains -- the re-encoded length and the 60-second warning are measured on
that, not on the span -- and an in-point inside a gap moves to where the
recording resumes (the plan says so).

**Caption fonts.** Captions are an ASS subtitle script burned in by libass
(FFmpeg's `subtitles` filter), which shapes right-to-left and complex scripts,
wraps, keeps text inside the frame, and stacks captions spoken at the same
time on DIFFERENT tracks instead of drawing them over each other. On one
track a line ends where the next begins, so a transcriber's few-millisecond
overlaps do not make the next line jump. Each caption's paragraph direction
comes from its own text, so a Hebrew or Arabic sentence ends -- punctuation
included -- at the left. A failed short's job error is FFmpeg's own reason --
including the subtitles filter's own failure, such as "Unable to open" its
script -- without libass's font and glyph lines, which name caption characters. `style.font` names a font FILE
already in the fonts directory (`<data>/fonts`); its own family and weight are
what libass is asked for. libass looks in that directory first and then, for
any glyph the chosen font lacks, at every font **installed on the machine**
through fontconfig -- so what a CJK, Arabic, Hebrew or emoji caption looks
like depends on the fonts installed. The Docker images install fontconfig with
DejaVu, which draws Arabic and Hebrew (shaped, right to left) and monochrome
symbols; CJK is not in the default image (88 MiB) and is added with
`--build-arg CAPTION_FONTS="fontconfig font-dejavu font-noto-cjk"` or by
dropping a `.ttf`/`.otf` that has the glyphs into `<data>/fonts`. libass draws
outline glyphs only, so a colour emoji font is never used: an emoji draws from
a monochrome font that has it (DejaVu has some) or as a box. On a
host install, `scripts/install.sh` (binary mode) installs fontconfig, DejaVu and
Noto CJK for you (`--no-cjk-fonts` skips CJK; see INSTALL.md, "Caption
fonts"); otherwise install fonts the usual way for the OS. The plan warns, naming
the script (never a character of what was said), when captions need glyphs
the bundled Inter does not have. An empty `style.outline` is the default
6 px; `-1` is none. A short carries at most 2000 caption events, with a
warning for the rest. Without libass (a Homebrew FFmpeg has none) the short is
made without captions and the plan says so.

**Load.** Every frame is re-encoded, so the in-point is exact whatever `mode`
says. The encode and every probe it runs are started below normal priority --
through `nice`/`ionice` on Linux and macOS, and in the `BELOW_NORMAL`
priority class on Windows -- so a live broadcast's encoders win the CPU. The
encoder's thread count is capped at half the cores unless the request sets
one; that bounds how many cores a short occupies at once, not its share of a
busy machine, which is what the priority is for. The job governor decides
when an export STARTS; one already running is not paused if a broadcast
begins. A short longer than 60 seconds is planned and exported with a
warning, not refused.
The job stores the caption tracks, style and font NAME -- never the words,
the font's path or the server's capabilities, because `/jobs` is readable by
a read token -- and the worker resolves them when it runs. A finished short's
job result carries `"vertical": true`; the playout offline card refuses one.

**Highlights.** `POST /clipper/recordings/{id}/highlights/scan` (body
`{"useModel": bool}`, optional) queues a `highlights.scan` job. It measures
loudness, lines chat up with the recording, and stores suggestions; it cuts
nothing. A session (a stream recorded as several files) has one review queue
and one scan, whichever of its files the request names. A scan already queued
for it absorbs the request; one that asks for scoring upgrades a queued plain
scan, and gets a scan of its own if the plain one is already running. Chat is
counted once per message across files whose clocks overlap. `chat_messages`
records no programme, so on an install with two programmes live at once, the
other programme's chat can count towards this recording's bursts.
With `useModel` the scan scores the transcript excerpts in one call, through
the Automod PRIMARY model's provider (OpenAI-compatible protocol only), when
**Use AI for highlight scoring** (`automod.highlightScoring`, off by default)
is switched on; the Automod model block itself need not be. It spends a budget
of its own, fails open, and reports `unavailable` when no suggestion has any
transcript. `GET /clipper/recordings/{id}/highlights` is the review queue: each
suggestion's `startMs`/`endMs`, `score`, the `signals` that fired (`chat`,
`loudness`, `model`, each with `peak` and `baseline`), its `excerpt` and `state`
(`pending`, `accepted`, `dismissed`), plus `modelAvailable` and `modelReason`.
Suggestions never overlap and never list a signal outside their span. A rescan
does not offer a moment again that is mostly inside one already decided.
`POST /clipper/highlights/{id}/accept` takes the `/export` body -- in and out
default to the suggestion's -- and queues exactly the export the editor would;
a second accept, or one after a dismiss, is `409`. `…/dismiss` decides it the
other way and queues nothing.

**Templates.** `GET /clipper/templates` lists saved `{id, name, vertical}`
templates beside `layouts`, `fonts`, `burnCaptions`, `maxShortSeconds` and
`defaultStyle`. `POST` saves `{name, vertical}`, replacing one of the same name
(1 to 60 characters, at most 100 templates); the whole template is validated,
caption style included even when captions are off in it, and a font it names
must be in the fonts directory. `DELETE /clipper/templates/{id}` removes one.

**`DELETE /library/recordings/{id}/transcript` takes an optional `?track=N`.**
Absent, it deletes the whole transcript; present, it deletes one track's, so a
single bad microphone can be re-run without discarding every other track's work
alongside it. `N` is zero-based, as track numbers are everywhere in this API,
and a negative or non-numeric one is `400` `invalid track`.

**`GET /library/recordings/{id}/transcript/export` takes `?format=srt|vtt|json`.**
It is the transcript as a caption file, served as an attachment with
`Cache-Control: no-store`. Any other format is `400`; a recording with no
transcript is `404`. It carries the same words as the transcript route, so a
`read` token is refused it the same way.

#### Searching transcripts

`GET /library/search` is the one route in this section with a query string
worth writing down. It needs an `admin` token or a session — see the denied
list above — and `q` is required; omitting it is a `400` naming the empty
query, not an empty result set.

| Parameter | Effect |
|---|---|
| `q` | **Required.** The search text |
| `prefix` | Treat the last word as a prefix, for search-as-you-type |
| `raw` | Pass `q` to the FTS engine as written, operators and all, instead of quoting it |
| `speaker` | One speaker label, as `GET /library` lists them |
| `recordingId` | Confine the search to one recording |
| `sessionId` | Confine it to one session |
| `track` | Confine it to one track, zero-based |
| `since`, `until` | Bound the time range. `2006-01-02` or full RFC3339 |
| `order` | `relevance` (the default), `time` (oldest first) or `recent` (newest first). Anything else is a `400` naming the three |
| `limit`, `offset` | The page. The store clamps `limit`; a negative `offset` is a `400` |
| `context` | How many segments either side of a hit to return |
| `snippetTokens` | How long the highlighted snippet is |

`prefix`, `raw` and every other boolean here accept `1`, `true`, `yes` or `on`;
anything else, including `0` and `false`, reads as off.

```sh
curl -H "Authorization: Bearer $TOKEN" \
  "https://host:8080/api/v1/library/search?q=sponsor&recordingId=42&order=recent&limit=20"
```

An invalid `recordingId`, `sessionId`, `track`, `since`, `until` or any of the
integer parameters is a `400` naming the one that did not parse, rather than a
result set quietly computed without it.

### Clips (rolling buffer)

| Method | Path |
|---|---|
| `GET` `POST` | `/clips` |
| `PUT` | `/clips/buffer` |
| `DELETE` | `/clips/{name}` |
| `GET` | `/clips/{name}/download` |

On `PUT /clips/buffer`, a `windowSeconds` of `0` or less means **leave the
window unchanged**, so a page that only toggles the switch does not need to know
the current value.

The buffer's switch and window are **stored per programme** and survive a
restart: a programme whose buffer was on comes back with it on, at the same
window. A programme that has never set it, including every one that predates
this, boots with it off. A failure to store the switch answers `500` and leaves
the buffer as it was; only a window outside the bounds answers `400`. The
`buffer` object in `GET /clips` carries `windowSeconds` (the configured window)
even while the buffer is off.

Each clip in `GET /clips` carries `seconds` (what it spans), `keyframeAligned`
and `note` (why a start is rough). They are what the capture measured and are
kept in a small record beside the clip, so they are only meaningful when
`measured` is `true`. A clip with no record (captured before records were kept,
or one whose record could not be written) has `measured: false`, `seconds: 0`
and `keyframeAligned: false`: its start was never checked, which is not the same
as a rough one.

`GET /clips`, `POST /clips` and `PUT /clips/buffer` are programme-scoped — the
buffer belongs to one source — so on an install with more than one they need
`?source=<id>`. See [Conventions](#conventions). `DELETE /clips/{name}` and
`GET /clips/{name}/download` are not — a clip already exists by name, and the
name is the whole address.

### Jobs

| Method | Path |
|---|---|
| `GET` | `/jobs`, `/jobs/overview` |
| `GET` `PUT` | `/jobs/policy` |
| `POST` | `/jobs/pause`, `/jobs/resume`, `/jobs/purge` |
| `GET` `DELETE` | `/jobs/{id}` |
| `POST` | `/jobs/{id}/cancel`, `/retry`, `/release` |

`GET /jobs` takes five filters, all query parameters:

| Parameter | Effect |
|---|---|
| `state` | One of `queued`, `running`, `done`, `failed`, `cancelled`, `deferred` — or `active`, which expands to `queued,running,deferred` |
| `kind` | The job kind |
| `target` | The job's target string, matched exactly |
| `recordingId` | The same thing for a recording, spelt the way a client already has it. Translated here to the recording target, so only one place knows how one is written |
| `limit` | How many rows to return |

`state` and `kind` are both repeatable **and** comma-separated, so
`?state=queued&state=running` and `?state=queued,running` are the same request.

```sh
curl -H "Authorization: Bearer $TOKEN" \
  "https://host:8080/api/v1/jobs?state=active&limit=50"
```

`active` is the filter the console's own page opens with. It is spelt out on
the server rather than in the client because two definitions of "active" drift.

**An unrecognised `state` is a `400` — `unknown job state "quued"` — not an
empty list**, and so is a negative `limit` or a `recordingId` that is not a
positive integer. "No jobs match" and "your filter is misspelt" look identical
in a table, so the server refuses to let them.

### Lifecycle webhooks

Signed POSTs on stream and destination transitions. One delivery per
transition, in order, for a script. See [HOOKS.md](HOOKS.md) for the envelope
and how to verify a signature.

| Method | Path |
|---|---|
| `GET` | `/hooks/meta` |
| `GET` `POST` | `/hooks` |
| `GET` `PUT` `DELETE` | `/hooks/{id}` |
| `POST` | `/hooks/{id}/test` |
| `GET` | `/hooks/{id}/deliveries` |

`POST /hooks` is the only call that ever returns the signing key, and it returns
it once. The stored URL is masked everywhere it is read back, so an edit that
submits the masked value unchanged keeps the real one.

**`POST /hooks` and `PUT /hooks/{id}` answer `400` for a non-public URL.** A URL
resolving to loopback, link-local (`169.254.169.254` included), RFC1918, RFC6598
or IPv6 ULA is refused, naming the hook:
`hook "x" targets a non-public address; set allowPrivateTarget to permit a
self-hosted endpoint on purpose`. Send `"allowPrivateTarget": true` in the same
body to mean it — it defaults to `false` and is read back with the hook. The
same check runs again at dial time on every delivery, so a name that changes its
answer later is refused then. See [HOOKS.md](HOOKS.md#private-and-lan-endpoints-allowprivatetarget).

### Storage targets (offload)

S3-compatible buckets (AWS S3, Cloudflare R2, Backblaze B2, MinIO, Wasabi) that
finished recordings are copied to. Mirror mode only: the local file is never
moved or deleted. See
[STORAGE.md](STORAGE.md).

| Method | Path |
|---|---|
| `GET` `POST` | `/storage/targets` |
| `GET` `PUT` `DELETE` | `/storage/targets/{id}` |
| `POST` | `/storage/targets/test` |
| `POST` | `/storage/targets/{id}/retry` |

**The secret access key is write-only.** It is sent as `secretAccessKey` on
`POST` or `PUT`, sealed with the install's secret key, and never returned:
responses carry `hasSecret` (and `secretUnreadable` when this machine's key
cannot open it). A `PUT` without it keeps the stored one. A `read` token gets
the target with `accessKeyId` blanked.

**`POST /storage/targets/test` is session-only**, like `/automod/test`: it
unseals the secret and sends signed requests out of the process, so no API
token reaches it. It takes the same body as a save (plus `id` to reuse a saved
target's secret), writes a small object under the prefix, reads it back, deletes
it, and answers `{"ok", "steps": [{"step": "put"|"get"|"delete", "ok", "error",
"skipped"}], "failedStep"}`.

**A literal private address is `400`** unless `"allowPrivateTarget": true`, and
the same netguard check runs again at dial time, as for webhooks. **`DELETE`**
tries to abort the target's unfinished multipart uploads on the service first;
objects already in the bucket stay there. The delete always succeeds. Uploads
it could not abort keep billing until a bucket lifecycle rule removes them, so
the answer then adds `warning` and `unabortedUploads: [{"key", "uploadId",
"relPath"}]` for aborting them with the provider.

**Updating a target is an admin call, like webhooks and the automod key**:
an `admin` token may change any field; a `read` token may not. The Test route
alone is session-only. A `PUT` that changes `endpoint`, `bucket`, `region`,
`accessKeyId` or `pathStyle` resets every file on the target to be uploaded
again at the new address, and an upload still running against the old one
cannot record its result.

**A saved secret is used only for the address it was saved for.** A `PUT` or a
Test that changes `endpoint`, `bucket`, `pathStyle` or `allowPrivateTarget` without a
`secretAccessKey` is `400` with `"code": "secret_required"`.

**Stuck items.** After `maxAttempts` consecutive failures (default 8, 1-100 per
target), or at once on an error waiting cannot cure (a refused credential, a
missing bucket, a key the file cannot have), an item is `stuck`: it is not
retried again on its own, and `offload.stuck` is raised as an alert, a webhook
and an events-stream event. `POST /storage/targets/{id}/retry` (every failed or
stuck item on the target) and `POST /library/recordings/{id}/offload/retry`
(one recording, every target) put them back with their attempts reset, and
answer `{"retried": n}`.

### Alerts and schedules

| Method | Path |
|---|---|
| `GET` | `/alerts/meta` |
| `GET` `POST` | `/alerts/rules` |
| `GET` `PUT` `DELETE` | `/alerts/rules/{id}` |
| `POST` | `/alerts/rules/{id}/test` |
| `GET` `POST` | `/schedules` |
| `GET` | `/schedules/runs` |
| `GET` `PUT` `DELETE` | `/schedules/{id}` |
| `GET` `PUT` `DELETE` | `/schedules/{id}/template` |
| `PUT` | `/schedules/{id}/template/thumbnail` |
| `GET` | `/recurring/occurrences` |
| `POST` | `/recurring/occurrences/{id}/skip`, `/recurring/occurrences/{id}/title` |

A schedule create or update may also return `warnings`, on the same terms as a
destination write. The one that exists today: a `once` schedule firing further
ahead than Facebook accepts a scheduled broadcast gets no event page, and is
told so. The schedule still saves and still runs.

A start schedule may carry a recurring broadcast template (`/schedules/{id}/template`).
The template is a title pattern, description, privacy, category and thumbnail; the
look-ahead creates the next occurrences as upcoming YouTube events. The calendar
(`/recurring/occurrences`, at most 90 days wide) lists them; skip cancels one occurrence's
event, and retitle edits one. See [RECURRING-EVENTS.md](RECURRING-EVENTS.md).

`DELETE /schedules/{id}` deletes the schedule's template with it. A schedule
without a template may have pre-announced events (Facebook, or YouTube without a
template); deleting it, switching it off, making it a stop or taking a
destination out of it withdraws those: YouTube's are cancelled, and Facebook's,
which cannot be cancelled from here, are named in `warnings` (on the delete) or
in the schedule's `warnings` (on an update) for removal on Facebook.

### Platforms, metadata, chat

| Method | Path |
|---|---|
| `GET` | `/platforms/presets`, `/platforms/capabilities`, `/platforms/guides`, `/platforms/registry` (the platform registry: names, stored value, which carry destinations and chat, the IVS and X title rules) |
| `GET` | `/platforms/credentials` |
| `PUT` `DELETE` | `/platforms/credentials/{platform}` |
| `POST` | `/platforms/credentials/{platform}/check` |
| `POST` | `/platforms/credentials/{platform}/device`, `/platforms/credentials/{platform}/device/poll` |
| `GET` | `/platforms/accounts`, `/platforms/accounts/{id}/stats`, `/destinations/{id}/facebook/stream-health` |
| `GET` | `/platforms/accounts/{id}/youtube/streams` — the connected channel's reusable streams for the destination picker: `{supported, streams: [{id, title, resolution, frameRate, streamStatus, health, current, usedBy}]}`; `?destinationId=` marks that destination's own stream `current` and lists the other destinations on each stream in `usedBy`. **Never a stream key or ingest address.** Refused to a read token. One YouTube quota unit per page |
| `GET` | `/platforms/accounts/{id}/youtube/events` — the channel's upcoming and active YouTube events for the destination dialog's event picker: `{supported, events: [{id, title, scheduledStart, privacy, status, enableAutoStart, enableAutoStop, boundStreamId, streamActive, onThisStream}]}`; `?destinationId=` sets `onThisStream` for that destination's own stream. **Never a stream key or ingest address.** Refused to a read token. Three YouTube quota units |
| `POST` | `/platforms/accounts/{id}/youtube/events/{eventId}/auto-start` — turn auto-start on for one event (`liveBroadcasts.update`, every other field carried through); only while the event is created or ready. The one place polyemesis edits an event's own flags, and only on this request |
| `GET` | `/youtube/studio-events` — YouTube Studio's own upcoming events for every connected YouTube account, for the schedule calendar: `{events: [{accountId, accountName, id, title, scheduledStart, privacy, status, enableAutoStart, studioUrl}], stale, refreshedAt}`. Read-only, **never a key**, refused to a read token. Each account is asked at most once every 15 minutes (three YouTube quota units); in between the cached answer is served, and a failed refresh serves the last one with the account named in `stale` |
| `DELETE` | `/platforms/accounts/{id}` |
| `GET` | `/oauth/{platform}/start`, `/callback` |
| `GET` | `/metadata`, `/metadata/broadcast-window` |
| `POST` | `/metadata/push`, `GET` `/metadata/push/{id}` |
| `GET` | `/chat`, `/chat/messages`, `/chat/search`, `/chat/users`, `/chat/users/notes`, `/chat/flags` |
| `GET` | `/chat/live` — which connected chats are live right now, for the composer's send targets |
| `GET` | `/chat/mutes`, `/chat/moderators` — X's muted viewers (with the end of each timed mute) and chat moderators; `platform` and `account` in the query. `/chat/moderators` answers `{moderators, appliesToAllBroadcasts}` for X, each moderator `{userId, username, name}`; for YouTube it answers `{moderators}` only, each `{id, channelId, displayName, ...}` (fields a platform does not use are left out) |
| `GET` | `/chat/export` — any window of stored chat, streamed as `json`, `csv` or `ndjson` |
| `GET` | `/chat/settings` — the room's current rules (slow mode, follower-only, ...), read from the platform; `platform` (Twitch only) and `account` in the query |
| `GET` | `/chat/moderators` — on YouTube, who may moderate a live chat (`liveChatModerators.list`); `platform` and `account` in the query. A read costs 50 YouTube quota units. Any other platform than X or YouTube is refused with 400 "cannot manage moderators on <platform>", before the parameters are checked |
| `GET` | `/analytics/live`, `/analytics/streams`, `/analytics/streams/{id}` |
| `POST` | `/chat/send` |
| `DELETE` | `/chat/messages` |
| `POST` | `/chat/messages/hide` |
| `POST` | `/chat/flags/release` — put a message a rule held off the overlay back on it |
| `POST` `DELETE` | `/chat/bans` |
| `POST` `DELETE` | `/chat/moderators` — on X, appoint or remove a moderator by `userId`; on YouTube, make a channel a moderator (`channelId`) or remove one (`id`, as the list returned it), 200 quota units each, and only the chat's channel owner may. X answers `{ids, appliesToAllBroadcasts}`; YouTube answers the moderator added, or `{"status":"removed"}`. Errors: 400 for a missing parameter or a platform that is not connected or cannot manage moderators, 502 when the platform itself refuses or fails |
| `PATCH` | `/chat/settings` |
| `GET` `POST` `PUT` `PATCH` `DELETE` | `/chat/twitch/{resource}` — Twitch's channel tools; the method picks the verb (see below) |
| `GET` | `/loudness`, `PUT` `/loudness` |

`POST /chat/send` posts a message, **by default only to the platforms that are
live**, and answers one result per connected chat. The body is `text`, plus an
optional target:

| Body | Goes to |
|---|---|
| `{"text": ...}` or `"to": "live"` | the live chats only (the default) |
| `"to": "all"` | every connected chat that can take a message (the behaviour before this default) |
| `"platforms": ["kick", "twitch"]` | every chat on those platforms (all of a platform's accounts), live or not; the others are not mentioned. A listed platform with no chat comes back `skipped`, `reason: "notConnected"` |
| `"accounts": [{"platform": "twitch", "account": "<ref>"}]` | exactly those chats, for an install with two channels on one platform; a named account with no chat comes back `notConnected` |

`to`, `platforms` and `accounts` are alternatives; two together, an unknown `to` or an
unknown platform is `400`. A chat is **live** when it has an enabled destination
that is on air (running, or reconnecting) linked to that account, or, for
YouTube and X, when the chat adapter reports a live chat or broadcast. A
destination with no linked account (a pasted stream key) counts for its
platform when exactly one chat account is connected there. Twitch's and Kick's
chat being connected says nothing about whether the channel is streaming, so it
is not used. Each connected chat that is not live comes back `skipped: true`,
`reason: "notLive"`, `detail: "not live"`. When no chat that can take a message
is live and no target is given, the answer is `409` (`code: "no_platform_live"`, "no platform is live; send "to":"all" or "platforms":[...] to choose"): a send never quietly goes nowhere. `reason` is additive
(`"notLive"`, `"notConnected"`); a platform that cannot post at all stays
`skipped` with its `detail` and no `reason`. A chat is a send target
(`canSend` on its row in `GET /chat`) only when polyemesis can post to that
platform and the capability matrix in `GET /platforms/capabilities` does not
mark its `chatSend` as `no`; any other chat comes back `skipped` with the
reason. Facebook is the case the matrix rules out.

`GET /chat/live` is deliberately readable with a `read` token, unlike `GET /chat`: it carries no message content and no credential, only the platform, the account ref and two booleans per chat, the same fields the account list already shows a read token.

`GET /chat/live` answers `{targets: [{platform, account, canSend, live}], anyLive}`,
the same reading a default send uses; the composer's chips come from it. Chat
polls (the console, MCP `start_poll` and `end_poll`, the Stream Deck poll key)
announce and report their result in the live chats only, by the same rule.

`POST /chat/send` also takes `replyTo` (`platform`, `account`, `id` of the
message being answered) and `asBot`. With `replyTo` the message is not fanned
out: it goes to that one platform account as a threaded reply and the response
carries a single result. Only Kick implements it (`reply_to_message_id`; `asBot`
sends as Kick's bot identity); any other platform comes back `skipped` with the
reason rather than posting an unthreaded line. Built to Kick's documentation and
not yet checked against a live account.

`POST /platforms/credentials/{platform}/check` asks the platform whether the
stored client credentials for it are still good, and answers with a verdict —
never with the credential. It is a `POST` because it makes an outbound call, and
it is refused to `read` tokens for the same reason: a route that exercises a
stored secret is not a read, whatever its verb.

The verdict the last save or check reached is stored with the pair, and
`GET /platforms/credentials` returns it on each row as `lastCheck`
(`state`, `method`, `detail`, `checkedAt`). The field is absent for a pair that
has never been checked, and saving a new pair clears the old pair's verdict.

#### Connecting an account with no callback URL

`/platforms/credentials/{platform}/device` is the **device code flow**: the way
to connect an account from a box no platform can redirect back to. The ordinary
`/oauth/{platform}/start` flow needs a redirect URI the platform will accept, and
a server reached as `https://192.168.1.50` or on a self-signed certificate has
none. This one removes the callback from the problem.

`POST …/device` asks the platform for a code and answers with `userCode`,
`verificationUri`, `expiresAt`, `intervalSeconds` and an opaque `handle`. The
operator types the code at the platform's own page — on a phone, on anything with
a browser — while the server holds the device code that redeems the token. **The
device code is never sent to the client.** The handle is what the client polls
with, exactly as the `state` parameter names a pending authorization-code flow.

`POST …/device/poll`, body `{"handle": "…"}`, answers `200` with a `state` of:

| `state` | meaning |
|---|---|
| `pending` | the operator has not finished yet. Wait `retryInSeconds` and ask again. **Not an error.** |
| `connected` | the account is stored and is in `account`. Stop polling. |
| `expired` | the code was used, timed out, or the server no longer holds the handle. Stop polling and start again. |

Only a real transport failure — the platform is down, rate-limiting, or refused
the token for an unclassified reason — leaves as a `502`, and the flow survives
one so a hiccup does not cost the operator their code.

The interval is enforced **on the server**: a poll that arrives early is answered
`pending` without a request leaving the process, because a client polling faster
than the platform asked spends the operator's whole app's rate limit mid-connect.

Exactly one platform offers this today, and the guide's `deviceFlow` field says
which — read it rather than hard-coding a name. A platform without it is refused
with a `400` naming the platform. `internal/oauth/device.go` records why the
other three are absent, and the three reasons differ.

`/metadata/broadcast-window` reports the period each platform will accept a
scheduled broadcast in, because they disagree and the composer has to say so
before you fill the form in rather than after.

#### Moderation

**Viewer notes.** `/chat/users/notes` keeps the operator's private note and tags
about one viewer, keyed by platform, account and author id. They are personal
data about people who chatted, so they are stored locally in the polyemesis
database (the `viewer_notes` table, copied with every backup of the data
directory), are admin-only, and `GET` is refused to a `read` token like
`/chat/users`. They are never sent to a platform, an overlay, the event stream
or a hook, and they are not removed when the chat retention window prunes the
scrollback: only deleting the note (or saving it empty) removes it.

`/chat/users` is the moderator's user card: what one person has said, newest
last. It reads polyemesis's own retained scrollback, not the platform — **no**
platform here publishes an API for a user's message history, Twitch included.
Its mod card is a web-app feature backed by internal endpoints. The trade is
depth for breadth: shallower than Twitch's card, and it works across all four
platforms at once.
The scrollback is a bounded replay buffer. For a durable copy of a recorded
stream's chat, see [CHAT-EXPORT.md](CHAT-EXPORT.md).

The card also carries `sanction`: the ban or timeout in force on that person,
**as polyemesis recorded it**. Every successful `POST /chat/bans` — the
operator's or automod's — is recorded, and a successful `DELETE /chat/bans`
clears it. `account` narrows the read to one channel; without it any channel on
the platform matches.

```json
"sanction": {"action": "timeout", "account": "acct", "until": "2026-11-01T18:10:00Z",
             "since": "2026-11-01T18:00:00Z", "by": "operator", "reason": "spam"}
```

| `action` | meaning |
|---|---|
| `ban` | a permanent ban. No `until`. |
| `timeout` | a timeout that ends at `until`. One whose `until` has passed reads as `none`. |
| `none` | polyemesis has **recorded** nothing that is still in force. Not authoritative: see below. |

`action` uses the same words as the `chat.moderation` event. A ban placed from
the platform's own dashboard, or by another moderator, is **not** recorded, so
`none` means "no ban placed through polyemesis", never "the platform has no
ban". Do not use it to stop someone lifting a ban: the console keeps Lift ban
available on `none`, and disables it only on a platform that cannot ban at
all. The field is **absent** when the record could not be read (no database,
or a failed read); treat absence as unknown.

`/chat/flags` is automod's review list: the messages it found something in,
newest first, one entry per message.

```json
{"flags": [{"message": {...}, "findings": [{"checker": "rules", "action": "flag",
            "category": "spam", "reason": "matched rule \"links\"", "ruleId": 7}],
            "acted": false, "at": "2026-11-01T18:00:03Z"}],
 "truncated": false, "counts": {"twitch": 1},
 "note": "Messages automod flagged since this server started, …"}
```

`counts` is how many messages are held per platform, over the whole list and
whatever `limit` or `platform` says, so `limit=1` is enough for a client that
only shows a count. `acted` is true only once an action automod performed on the
message — hide, delete, time out, ban — **succeeded**; a finding that only flags,
or an action the platform refused or the queue dropped, leaves it false.
`message` is the chat message as `/chat/messages` returns it. `findings` is
every opinion recorded about it, the fast checkers' and the model's together.
A finding's `reason` is the operator's own words or a
closed-set category reason — the model's own prose is never included. The list
is kept **in memory only**: it holds the most recent 500, and it is **empty
again after a restart**, because nothing is written to disk. An entry stays after its message is deleted or retracted: it is a record of
automod's decisions, not a copy of the scrollback. `platform=` narrows it and
`limit=` bounds it the same way as the other chat reads.

`/chat/search?q=` finds a message again, matching on its text **or its author's
name**, newest first — the one read here that is not chronological, because a
result list answers "where did that comment go" and burying the likeliest answer
at the bottom would be perverse. `platform=` narrows it to one tab and `limit=`
bounds the page.

It searches the database and never the Hub's in-memory ring, which holds only
what the current process has seen; "find the comment from earlier" is precisely
the question a process-lifetime buffer cannot answer. The same caveat as
`/chat/users` applies and applies harder: the response carries `retentionNote`
and `truncated` because search is the one place an operator can conclude
something did *not* happen. **An empty result means "not in the scrollback we
kept", never "never said"** — so render the note alongside no-results, not only
alongside a full page.

**Every moderation route is addressed by query parameters, not by path
segments or a body.** A message id is an opaque platform-issued string and an
account ref is whatever the platform calls an account; neither survives a path
segment reliably.

| Route | Parameters |
|---|---|
| `DELETE /chat/messages` | `platform`, `id` (both required), `account` |
| `POST /chat/messages/hide` | `platform`, `id` (both required), `account`, `scope`, `hidden` |
| `POST /chat/flags/release` | `platform`, `id` (both required), `account` |
| `POST /chat/bans` | `platform`, `userId` (both required), `account`, `seconds`, `reason`, `messageId` (X only: mute and remove that message in one call) |
| `POST /chat/moderators` | `platform`, `userId` (both required), `account`. X only. A moderator acts on every broadcast the account hosts, not one, and X allows 20 |
| `DELETE /chat/moderators` | `platform`, `userId` (both required), `account`. X only |
| `GET /chat/mutes` | `platform` (required), `account`. X only; only the broadcast owner's own mutes are listed. `truncated` is `true` when X held more than the first 2,000 |
| `GET /chat/moderators` | `platform` (required), `account`. X only |
| `DELETE /chat/bans` | `platform`, `userId` (both required), `account` |
| `GET /chat/moderators` | `platform` (required), `account` |
| `POST /chat/moderators` | `platform`, `channelId` (both required), `account` |
| `DELETE /chat/moderators` | `platform`, `id` (both required), `account` |
| `PATCH /chat/settings` | `platform` (required), `account`, plus the rules in the JSON body |
| `GET /chat/users` | `platform`, `authorId` (both required), `account`, `limit` |
| `GET /chat/users/notes` | `platform`, `authorId` (both required), `account`. Answers the viewer's `{platform, account, authorId, note, tags, updatedAt, updatedBy}`; a viewer with no note answers an empty one. With no `authorId` it lists the tagged viewers instead, `{viewers: [{platform, account, authorId, tags}], presetTags}`, tags only and never note text |
| `PUT /chat/users/notes` | `platform`, `authorId` (both required), `account`; body `{note, tags}`. `note` is at most 1,000 characters, `tags` at most 10 of up to 32 characters each (over either is `400`). A note with no text and no tags is deleted |
| `DELETE /chat/users/notes` | `platform`, `authorId` (both required), `account`. A missing note is success |
| `GET /chat/flags` | `platform`, `limit` |
| `GET /chat/messages` | `platform`, `limit` |
| `GET /chat/search` | `q`, `platform`, `limit` |

A missing required parameter is a `400` saying which: `platform and id are
required`, `platform and userId are required`, `platform and authorId are
required`, `platform is required`. `account` is optional everywhere it appears
and names which connected account on that platform to act as, for an install
with more than one. `limit` defaults to `300` — roughly a screenful of
scrollback and the room to scroll up through it — and is clamped to `2000`; a
value that is zero, negative or not a number silently takes the default.

**Exporting chat.** Two read-denied downloads, because the body is what viewers
wrote under their names. Both stream, so a long window is never held in memory,
and both set a `Content-Disposition` filename.

| Route | Parameters |
|---|---|
| `GET /recordings/{id}/chat` | `format` = `json` (default) or `vtt` |
| `GET /chat/export` | `from` (required), `to` (default now), `format` = `json` (default), `csv` or `ndjson`, `platform` |

`from` and `to` are RFC 3339 times or Unix milliseconds, `to` must be after
`from`, and every bad parameter is a `400` before any byte is sent. The window
is on the **stored message time** (`at_ms`): the platform's own timestamp where
its adapter supplies one, otherwise the moment this server received the message.
It is the clock the highlight scanner lines chat up with a recording by. Messages polyemesis sent itself are never included,
and neither are messages a moderator deleted or the operator hid (both remove
the stored row).

`GET /recordings/{id}/chat` serves the file saved beside the recording when
there is one (see [CHAT-EXPORT.md](CHAT-EXPORT.md)),
and otherwise builds the same file from the chat table if it still holds the
recording's window. When neither does it is a `404` saying so; a recording whose
chat was merely quiet is a valid file with no messages. `json` carries a header
(`schema`, `generator`, `recording`, `from`, `to`, `platforms`, `messageCount`,
`complete`, and `retainedFrom` when the purge reached into the window) then
`messages`; `vtt` is one cue per message, `[PLATFORM] name: text`. CSV cells
that begin with `=`, `+`, `-` or `@` are written with a leading `'` so a
spreadsheet does not run them. `csv` and `ndjson` have no header, so ask for
`json` when you need to know whether the window was complete.
Each row of `GET /recordings` carries `chatSaved`, true when that file exists.

`DELETE /chat/messages` removes one message on the platform. The platform is
asked first and the local copy is only dropped once it agreed, because the
other order leaves a message deleted in polyemesis and still on every viewer's
screen — the exact failure the button exists to prevent.

**`POST /chat/messages/hide` is local by default, on every platform including
Facebook.** `scope` is the switch, and the default is the half that cannot
overreach:

| `scope` | What happens |
|---|---|
| omitted, or `local` | polyemesis stops showing the message. Works everywhere, because it asks nobody's permission — and **every viewer still sees it** |
| `platform` | The platform hides it from viewers. Only Facebook can, and only because its live chat is a comment thread with an `is_hidden` field |

Anything else is a `400`: `scope must be "local" (hide it here only) or
"platform" (hide it from viewers)`. The `200` says which happened in words, not
just a status — a local hide comes back with `"scope": "local"` and a `detail`
of `Hidden in polyemesis only. Everyone watching on facebook can still see this
message.` An operator who believes a local hide cleared their audience's
screens has been misled by their own tool, so the response refuses to let them.

A platform hide is the reversible one, and `hidden=false` is how it is
reversed:

```sh
curl -H "Authorization: Bearer $TOKEN" -X POST \
  "https://host:8080/api/v1/chat/messages/hide?platform=facebook&id=12345_67890&scope=platform&hidden=false"
```

Only the platform scope can be undone. A local hide is forgotten rather than
flagged, and restoring a platform hide does not bring the message back into
this pane either — polyemesis does not re-fetch what it has dropped.

`POST` and `DELETE /chat/bans` ban, time out, and lift either. **The duration
is `?seconds=`, a whole number of seconds, and it is the only unit on the
wire.** `?seconds=600` is ten minutes everywhere. A value that is not a
non-negative integer is a `400`: `seconds must be a whole number of seconds, or
omitted for a permanent ban`.

**Omitting `seconds`, or sending `0`, is a PERMANENT ban** — that is all three
platforms' own convention, so it is kept rather than invented around, but it
means a client computing a duration that comes out empty or zero issues a
permanent ban on a live channel rather than a short timeout. Guard the
arithmetic before the request, not after.

```sh
# ten-minute timeout
curl -H "Authorization: Bearer $TOKEN" -X POST \
  "https://host:8080/api/v1/chat/bans?platform=twitch&userId=123456&seconds=600&reason=spam"

# permanent
curl -H "Authorization: Bearer $TOKEN" -X POST \
  "https://host:8080/api/v1/chat/bans?platform=twitch&userId=123456"
```

Seconds rather than each platform's own unit because the platforms disagree:
YouTube and Twitch count seconds, Kick counts *minutes*, so a `600` passed
straight through would be ten minutes on two platforms and ten hours on the
third. Each adapter converts at the last moment and rounds **up**, because
truncating 30 seconds to zero minutes would reach Kick as a permanent ban.

The `200` reports the verb back — `{"status": "timed out", "scope": "10m0s"}`
for a bounded ban, `{"status": "banned", "scope": "permanent"}` otherwise —
because those are different things to have just done and the caller should not
have to infer which from the request it sent.

`PATCH /chat/settings` is Twitch's channel rules — slow mode, followers-only,
subscribers-only, no repeated messages. It is a `PATCH` with pointer fields all
the way down: an omitted field means "leave it alone", which is the only way to
express "turn slow mode on and touch nothing else" without switching
followers-only off as a side effect.

### Twitch channel tools

`/chat/twitch/{resource}` is one path for everything a Twitch broadcaster or
moderator does to a room or a role. The method is the verb, `account` in the
query names which connected Twitch account to act as, and the body (for `POST`,
`PUT`, `PATCH`) is JSON. A refusal is a `400` (`502` for a `GET`) carrying
Twitch's own reason, with what to do about it: an account connected before the
channel-tool scopes (Twitch ScopeVersion 6) is told to reconnect once. Built from
Twitch's published reference and **not yet exercised against a live account**;
the capability matrix reads *Unverified* for that reason.

| Method | `{resource}` | What it does |
|---|---|---|
| `POST` | `announcements` | `message` (500 characters), `color` (`primary`, `blue`, `green`, `orange`, `purple`) |
| `POST` | `shoutouts` | `login` or `userId`. Answers the cooldowns polyemesis has counted (one per 2 minutes, one per target per 60); `GET shoutout-cooldowns` reads them. Shoutouts sent from Twitch's own site are not seen |
| `GET` `PUT` `PATCH` `DELETE` | `pin` | read the pinned message; pin, change or remove one. `messageId`, `durationSeconds` (30–1800, or omit to pin until the stream ends) |
| `GET` `PUT` | `shield` | Shield Mode state; `{"active": true}` |
| `POST` | `warnings` | `login` or `userId`, `reason` (required, 500 characters) |
| `GET` `POST` `DELETE` | `blocked-terms` | list, add (`text`, 2–500 characters, `*` only at an end of a word), remove (`id` in the query) |
| `POST` | `blocked-terms-sync` | adds the enabled automod rules whose pattern is a plain term (no regex metacharacter) to Twitch. Adds only, never removes; answers `added`, `present` and `skipped` with a reason each |
| `GET` `POST` `DELETE` | `pack-terms`, `pack-terms-sync` | the recommended-protection pack on Twitch's blocked terms. `GET pack-terms` answers counts (`eligible`, `recorded`, `pushedPackVersion`, `packVersion`, `on`); `POST pack-terms-sync` reconciles the pack's severe hate terms (plus the operator's added severe terms, minus allowed words) and answers counts, `restored` (terms polyemesis had added that the operator removed on Twitch, put back), `remaining` and `done`, adding at most one batch per call, so re-post until `done`; `DELETE pack-terms` removes exactly the terms polyemesis added. A term id is recorded, per channel and with a hash of the term, in `automod.protection.native.twitch.channels[].addedTermIds` only when the add itself created it (absent from the list just read, `created_at` within seconds of Twitch's own clock). Needs protection on (`400` otherwise); one at a time (`409`). No term is ever in an answer, and `GET /settings` carries hashes, not terms; if the record cannot be written the error says how many terms were added but not recorded |
| `PUT` | `pack-automod-level` | `level` 1 or 2: raises every AutoMod category except swearing to at least that level, never lowers one, and answers `before` and `after` |
| `POST` | `pack-protected-names` | reads the moderators and VIPs and teaches the impersonation detector their names (in memory, bounded). Answers `moderators`, `vips` and a `vipNote` when the VIP list could not be read |
| `GET` | `chatters` | Twitch's count of everyone connected to chat; `list=1` adds the names (capped at five pages) |
| `GET` `PUT` | `automod-settings` | Twitch's AutoMod levels (0–4). The `PUT` replaces: send `settings.overallLevel` alone, or all eight categories |
| `POST` | `held-messages` | `messageId`, `allow` (true approves, false denies) a message AutoMod is holding. Receiving the held messages needs EventSub and is not built; the console has the controls for an id supplied by hand |
| `GET` `POST` `DELETE` | `roles` | `role=moderator` or `vip`; list, add, remove (`login` or `userId`). Broadcaster only. VIPs need Twitch's Build a Community requirement, and the refusal says so |
| `GET` | `banned` | bans and unexpired timeouts. Broadcaster only |
| `GET` `PATCH` | `unban-requests` | list by `status` (default `pending`); resolve with `id`, `status` (`approved` or `denied`), `resolutionText` |
| `POST` `DELETE` | `suspicious` | flag (`status` `ACTIVE_MONITORING` or `RESTRICTED`) or clear a chatter. Twitch publishes no list of flagged users, so there is none here |

Every `GET` is refused to a `read` token.

One deletion trap is worth stating because the platform's own API hides it:
`DELETE /helix/moderation/chat` with **no** `message_id` deletes every message in
the channel and returns success. polyemesis refuses an empty id before the URL
is built.

### Cross-platform analytics

| Method | Path |
|---|---|
| `GET` | `/analytics/live` |
| `GET` | `/analytics/streams` |
| `GET` | `/analytics/streams/{id}` |

Admin-only: all three are refused to a `read` token (see the table near the top).
None of them calls a platform. They read what the audience sampler stored: while
any destination is running it asks each connected account that a running
destination streams to for its viewer count, every `analytics.intervalSeconds`
(default 60, 30–900). A running vertical half is read through its paired
horizontal's account, once per broadcast; a running destination with a pasted
key and no connected account is a reading with `reason: "unlinked"`.

**YouTube quota.** Every YouTube spender — chat, the vertical read, title push,
thumbnails, compliance, the broadcast lifecycle and this sampler — draws on one
daily allowance, bound to the configured Google client and sized by
`chat.youtubeQuotaUnits`. Saving a different client starts a new tally (it is a
different project); until YouTube credentials are stored, or after they are
deleted, the sampler does not read YouTube. The
sampler finds each account's live video once (`liveBroadcasts.list`, 1 unit) and
then spends **1 unit a tick** on `videos.list` against the remembered id. It is
held to **15%** of the allowance: one account at 60 s is 1,440 units per 24 h on
air, inside the 1,500-unit share of a default 10,000; when the share cannot
afford the configured interval until the reset, the wait is stretched and
`effectiveIntervalSeconds` / `stretched` say so. A refused or spent quota is a
reading with `reason: "quota"`, never a stale number, and YouTube's own
`quotaExceeded` pauses every spender until the reset. A platform's 429 is
honoured: no account on that platform is asked again until its `Retry-After`
passes (the rate bucket is the app's).
Finished streams are kept for `analytics.retentionDays` (default 90); a stream
on air for 24 hours is closed and a new one opened, so retention reaches a
broadcast that never stops.

**A count the platform did not report is absent, never `0`.** A reading carries
`viewers` only when the platform sent one; otherwise `reason` says why —
`offline`, `hidden` (live, no count: a hidden YouTube count, a Kick streamer who
opted out, Twitch sending none), `starting` (not live yet, within two intervals
— at least two minutes — of its destination coming on air), `quota`, `error`
or `unlinked`. `total` sums the
readings that carried a count and is absent when none did; `reported` says how
many did. A tick at which a platform failed (`starting`, `quota` or `error`) is
`partial`: its total is the rest of the audience, so it is left out of the
sparkline, the stream's peak and average, the scrape's
`polyemesis_audience_viewers` and the MQTT total.

`/analytics/live` is the panel: `onAir`, the open `stream` (`id`, `startedAt`),
the last tick's `readings`, `total`, `reported`, a sparkline of tick totals in
`points` (a tick at which nothing reported has no `total`, so the line has a
gap), and `player` — the public player's QoE since the stream began (sessions,
startups, rebuffers, `sessionsWithErrors`, the startup histogram). The public
player is a reading of its own with `platform: "player"`, counted from the
playout origin's session table and added to the total once (the panel labels
the total "including the public player"). `onAir` is checked when the request is
made, not only at the last tick: a destination that started since that tick
reads `onAir: true` with `pending: true` and no readings until the next
sample, and one that stopped since reads `onAir: false`.

`/analytics/streams` lists the newest 100 streams with `peakTotal` and
`averageTotal`. `/analytics/streams/{id}` is the report: per account `samples`,
`reported`, `peak` and `average` (over the samples that reported only), the
stream's `peakTotal` (the highest single-tick total, not a sum of per-platform
peaks), chat messages per platform, the ten `topChatters`, the player's QoE over
the stream, and the `recordings` and `clips` made during it. Chat is counted from
every running destination's connected account, including platforms with no
viewer count (Facebook, Rumble, X), and -- for a destination with a pasted key
and no account -- from the chat attached for its platform, from one interval before the stream starts to
its last on-air tick; an ended stream's peak and average are the ones stored at
its close. `?format=csv`
returns the same report as CSV, where a count nobody sent reads `not reported`
and a cell a spreadsheet would run as a formula is prefixed with `'`.

Watch time and unique viewers are not reported: no platform here exposes them
live, and polyemesis does not estimate them.

### Chat polls

| Method | Path |
|---|---|
| `GET` | `/polls`, `/polls/{id}`, `/polls/export` |
| `POST` | `/polls`, `/polls/{id}/end` |

`POST /polls` starts a poll and answers `201` with it:

```json
{"question": "Next map?", "options": ["Dust", "Mirage"], "durationSeconds": 120,
 "mirrorTwitch": true, "mirrorYouTube": false, "mirrorFacebook": false}
```

`mirrorFacebook` also runs it as a native poll on every connected Facebook live
video. Facebook accepts a poll only while the video is live, and answers a poll
started earlier with a refusal that is reported per account in the result.

A second poll while one runs is `409`; a question, option or duration outside
the limits is `400`. `POST /polls/{id}/end` ends it early (`409` if that poll
is not the one running). `GET /polls` is `{"current": …, "history": […]}`,
newest first, with `?since=`, `?until=` (RFC 3339) and `?limit=`.
`GET /polls/export` is CSV by default (`?format=json`, `?id=N`).

A poll is counts per option and per platform, and never names a voter, so the
three `GET`s are open to `read` tokens. Starting and ending post into every
chat as you and need `admin`. The rules, the poll widget and native Twitch polls
are in [POLLS.md](POLLS.md).

### Viewer activity

| Method | Path |
|---|---|
| `GET` | `/activity`, `/activity/sources` |
| `POST` | `/activity/test`, `/activity/{id}/replay` |

Follows, subs, gifts, tips, raids and the platform's own stream reports, as one
event ([ACTIVITY.md](ACTIVITY.md)). The word is *activity*, never *alert*: that
stays the operator's alert. An activity names viewers and carries words they
wrote, so both `GET`s are refused to `read` tokens, as chat is; both `POST`s need
`admin`, because they reach the on-air overlay.

`GET /activity?limit=&platform=&kind=` is `{"enabled": true, "events": […]}`,
newest first, up to 500, from memory (a restart empties it). `GET
/activity/sources` is `{"enabled", "kinds", "platforms", "sources", "stats",
"overlay"?}`: per account, whether activity is flowing and which kinds are on,
unavailable to that account, or need a reconnect.

`POST /activity/test` sends a canned event through the real path with no account
connected: `{"kind": "tip", "platform": "twitch", "overrides": {"name": "Mara",
"amount": {"unit": "bits", "units": 500}}}`. It answers `200` with `{"accepted",
"reason"?, "detail"?, "event"}` (`accepted: false` means your settings turned
that kind off), `400` for an unknown kind or platform or overrides that make an
invalid event, and `429` with `Retry-After: 1` past two a second. `POST
/activity/{id}/replay` draws a remembered event on the alerts overlay again and
answers `404` if it is no longer held or is not a kind an overlay shows.

The same events arrive live on `GET /events?topics=activity` ([EVENTS.md](EVENTS.md#activity))
and as the opt-in `activity` [webhook trigger](HOOKS.md#the-activity-trigger-opt-in).
The settings are `settings.activity` on `GET`/`PUT /settings`.

## WebSocket

`GET /ws` upgrades and then pushes status, audio levels, process logs, loudness
reports and chat as they happen. It is the same data the polling routes return —
use it when you want changes rather than snapshots.

The upgrade is programme-scoped like the polling routes it replaces: on an
install with more than one source, connect to `/api/v1/ws?source=<id>` or the
upgrade is refused `400` `source_required` before it happens. That scope covers
the opening burst — the snapshot the server assembles for the client — but not
the stream that follows: every engine publishes onto the same socket, so frames
produced by other programmes arrive on it too. They are source-tagged, each
`status` frame carrying `source.id` and `source.name`, so a client can tell them
apart on `status.source.id`. A `levels` frame is tagged the same way: `peak` and
`rms` as before, plus `source.id` and `source.name` for the programme the reading
was measured on. Drop a levels frame whose `source.id` is not the programme you
are drawing, or its tracks get drawn over the wrong programme's meters. What a UI cannot do is keep one status series and
one bitrate series for the socket — those get redrawn from whichever engine
spoke last — which is why a multi-source grid polls `GET /previews` instead of
deriving one from this feed.

`/ws` is the console's own feed and its frames are not a stable contract. A
program that wants to be told what happened should read the [events
stream](EVENTS.md) (`GET /events`) instead: a versioned envelope, numbered
events and replay after a disconnect.

## A worked example

Add a destination carrying tracks 1 and 3, mixed to stereo:

```sh
TOKEN=pmk_...
curl -H "Authorization: Bearer $TOKEN" \
     -H "Content-Type: application/json" \
     -X POST https://host:8080/api/v1/destinations \
     -d '{
       "name": "Second language",
       "kind": "rtmp",
       "url": "rtmp://live.example.com/app",
       "streamKey": "...",
       "enabled": true,
       "audioBitrate": 160,
       "profile": {
         "mode": "simple",
         "sampleRate": 48000,
         "normalize": "off",
         "tracks": [
           {"track": 0, "enabled": true,  "gain": 1.0},
           {"track": 1, "enabled": false, "gain": 1.0},
           {"track": 2, "enabled": true,  "gain": 1.0}
         ]
       }
     }'
```

Track numbers are **zero-based in the API** and shown one-based in the UI, which
is why "tracks 1 and 3" is `0` and `2` here.
