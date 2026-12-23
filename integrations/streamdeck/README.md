# polyemesis Stream Deck plugin

An Elgato Stream Deck plugin for a polyemesis install. It shows what each
destination is really doing, starts and stops destinations, mutes and sets the
gain of one audio track on a destination, and shows the audio meters on a
Stream Deck+ dial.

It talks to the install over its REST API. It needs a pairing token. It does not
run any media itself.

## Requirements

Meters poll `GET /api/v1/levels` per programme. A WebSocket is not used for them,
because a levels frame on `/ws` carries no engine id, so on a multi-programme
install the socket interleaves every programme's meters.

- Stream Deck app 7.6 or later (the Neo Infobar action needs it), and the plugin
  runs on Node 24.
- A polyemesis install with the connection-check, stop-impact, recording and
  routing-preset routes (`GET /api/v1/auth/connection`,
  `GET /api/v1/destinations/stop-impact`, `GET` and `POST /api/v1/recording`,
  `GET /api/v1/routing/presets`, `POST /api/v1/routing/presets/{preset}/apply`).
- For the Mute track key and the Track gain dial, an install with live track gain
  (`POST /api/v1/destinations/{id}/tracks/{track}/gain`). They also read
  `GET /api/v1/destinations` and `GET /api/v1/source`.

## Pairing

1. In the install's Settings, create an API token. A read token is enough to
   show state. Start, stop, failover, record, preset, track mute and track gain
   controls, and the Viewers key, need an **admin**
   token, and the plugin says so on the key instead of failing with a 403. A
   read token sends no write request at all.
2. In the Stream Deck app, open any polyemesis action and paste the server
   address and token. Press **Test connection**.
3. For an install with a self-signed certificate, copy the CA from
   `GET /api/v1/tls/ca` and paste it into the **Certificate** field. The CA is
   added to the roots the plugin's own requests trust, alongside Node's bundled
   public roots. The operating system's trust store is not touched.
   Verification is never switched off.

The token is saved in the plugin's global settings only. It is never stored in
action settings, so it does not travel with a profile export.

## Keys

| Action | What it does |
| --- | --- |
| Destination | Shows one destination's live state, with the destination's name written at the top of the key and, when the name does not already say it, the platform's name (YouTube, Twitch, Kick, Facebook or X) under it, above the state. No platform logo is drawn. Tap to start it when it is off, or to retry it when it shows **Failed**, or **Held** after repeated quick rejections (the console's Retry). A tap in any other state does nothing. Needs admin to start or retry. |
| Go live | Starts every destination on the key's programme. Needs admin. |
| Stop all | Hold to stop every destination on the key's programme. Shows how many YouTube broadcasts a stop would end, and refuses if that count cannot be loaded. Needs admin. |
| Stop destination | Hold to stop one destination. Shows how many YouTube broadcasts that stop would end, read from the server for that destination, and refuses if the count cannot be loaded or the destination is unknown. With **Cut the delayed tail** ticked, the hold also cuts the destination's broadcast delay buffer (see below). Needs admin. |
| Dump delay | Hold to drop the newest part of a delayed destination's buffer while it is on the air (see below). Leave the destination empty to dump every delayed destination of the key's programme; on an install with more than one programme the key must then name its programme. Needs admin. |
| Record | Shows the install-wide recording switch: **Recording**, **Record off**, **Not running**, or **HALTED: DISK** with the reason when the free-space floor stopped it. Tap to switch. Recording is not per programme, so the key does not take a programme. Needs admin to switch. |
| Routing preset | Hold to apply a routing preset to every destination on the key's programme. The server saves it as the routing editor does: a level-only change goes out live, and only destinations whose audio graph changes restart. Muted tracks and music guards stay. The preset list comes from the install. Shows **Applied to N** after a hold, an alert when no destination took it, and **No ingest** when the install has no programme to apply to. Needs admin. |
| Chat poll | Starts the chat poll set on the key (a question, two to six options, one per line, and a duration), announced in the chats that are live (a connected chat whose platform has nothing on air is skipped). While a poll runs the key shows **Poll on** with the votes so far and the time left, then **Counting** while the last votes are judged; hold it to end the poll early. Counts only: the key never names a voter. Install-wide, so it takes no programme. Needs admin to start or end. |
| Failover | Shows which source is on air. Tap to hand control back to automatic. Needs admin. |
| Mute track | Shows whether one audio track is muted on one destination: **MUTED** (red, a crossed speaker) or **Unmuted**. Tap to switch. Shows **Not available** for a destination that passes its audio through unchanged (audio copy), and for any change the server refuses, with the server's reason. Needs admin to switch. |
| Track gain (dial) | One audio track's gain on one destination. Turn for 0.5 dB a step, push to mute or unmute, touch the strip for 0 dB. The strip shows the destination and track, the level in dB and a bar, and **MUTED**, **NO FEED** or **matrix: use UI**. Needs admin to change. |
| Viewers (key or dial) | The audience across every platform, or one platform's (YouTube, Twitch, Kick or the public player) picked in the key's settings, from the install's analytics sampler. **Off air** while no destination runs; **Not reported** -- never 0 -- when the platform sent no count. On a dial the strip shows the platform and its count. Install-wide, so it takes no programme. Needs admin to show: a read token shows **Needs admin token**. |
| Stream status (Neo Infobar) | Display only. How many destinations are live out of those switched on, then the most serious problem or, with none, the viewer total (admin token). Its two lines are built in `src/status.ts` on the layout in `layouts/status.json`. |
| Meter (dial) | The loudest channel on this install's meters, read from `GET /levels` for the key's programme. Shows NO FEED when the server reports the feed stale or unreachable. |

Record is a tap, not a hold, so one press starts or stops recording for every
programme. Stopping a recording does not end a broadcast; a stop is a hold because
it ends YouTube broadcasts for good.

## Broadcast delay: cut the tail, dump

Both act on a destination with a broadcast delay
([docs/BROADCAST-DELAY.md](../../docs/BROADCAST-DELAY.md)). Both throw programme
away for good, so both are a **hold of 1.5 s**, like the stop keys: a tap, or a
release before the hold completes, sends nothing. What the hold acts on (the
destination, the cut option, the seconds) is read when the key goes down, so
changing the key's settings while it is held does not change what it does.

**Cut the delayed tail** is an option on the Stop destination key, because it is
the same request, the same destination and the same hold. With it ticked, the
held stop is sent as `POST /destinations/{id}/stop?now=true`: nothing still
buffered airs. A stopped delayed destination keeps airing its buffered tail; while
it does, the Stop destination key shows **Tail 42s** (the time left, rounded up),
and with the option ticked **Hold to cut**, and a hold cuts that tail. Without the
option the key only shows the tail running out.

**Dump delay** drops the newest part of the buffer
(`POST /destinations/{id}/delay/dump`). The stream keeps running; the viewers never
see what was dropped. **The delay stays shorter until the destination next
starts**: there is no rebuild while it is on the air. The key shows the delay as it
runs, **Delay 18/30s** after a dump (running/configured) or **Delay 30s** before
one. It says when a dump would be refused: **Buffering delay** while the buffer
fills, **Airing delay tail** after a stop, **Nothing to dump**, or **No delay**.
The server answers a dump only once the stream resumes at the next keyframe, which
can take up to 12 seconds, so the key waits up to 20 seconds for it (other keys
give up after 5) and shows **Dumping…** from the end of the hold until the answer.
A second hold while it shows **Dumping…** does nothing. Then it shows **Dumped
12s** (what the server dropped, which can be a little more than asked, because
the cut is at a keyframe) for three seconds; when the server has nothing to dump
it alerts and goes back to its face.

- **Seconds to dump**: empty uses the destination's own default dump seconds
  (its `delayDumpSeconds`, kept on the server); a destination with none drops
  everything since the last dump point. Otherwise a whole number from 1 to 900; any other value
  is refused on the key (**Seconds: 1–900**), never read as empty, because empty can
  be the larger dump.
- **Destination ID**: empty dumps every delayed destination of the programme in
  one request (`POST /destinations/delay/dump-all`). The key then shows how many
  are ready to dump, and after a hold how many were dumped. It alerts if any of
  them failed. At key down it reads the status fresh and arms only if at least one
  destination of the programme is ready to dump now; the held key shows that count
  (**Hold to dump all / 2 delayed**). If that read fails, or nothing is ready, it
  alerts and does not arm.
- **Programme ID** with an empty Destination ID: on an install with more than one
  programme the key must name one. With none it alerts with **Set a programme** and
  does not arm, and it does the same when it cannot read the programme list. The
  key never asks the server to dump every programme at once.

## Track mute and gain

The Mute track key and the Track gain dial each act on one track of one
destination. In the inspector, pick the programme, then a destination on it,
then a track from that destination's selection. A track is named by its label
from the install's Settings, or by its title, or else by its number. Only the
tracks in the destination's selection are offered, because the server takes no
level for any other.

Both show the level the install has **stored**, read on the same two-second tick
as the other keys. So a mute made in the UI or over the API shows on the key too.
A tap or a push reads it fresh first, so it flips what the install has now.

A change reaches the output in one of two ways, and the key says which for three
seconds:

- **Applied live.** The running FFmpeg took the new level on its command channel.
  Viewers hear the change and nothing else.
- **Applied by restart**, with the server's reason, on its own orange face with a
  circular arrow. A running destination was restarted to take the level, so
  viewers saw a reconnect. A Windows server always restarts, because live level
  changes have no verified path there. A destination that is not running stores
  the level and says so in the reason; it takes effect when the destination starts.

The dial shows a restart the same way, and how a push applied. It does not flash
"Applied live" on every step of a turn.

A matrix mix sets its gain per cell, so the server refuses a track gain there.
The dial says **matrix: use UI** and sends nothing when turned or touched. A mute
still applies to a matrix mix, so the key and a push of the dial still work. A
destination with audio copy on has no level stage at all, so both controls show
**Not available** and send nothing.

The dial steps in decibels, not linear gain. Loudness is heard on a log scale: a
linear step of 0.05 is 0.4 dB at unity but 6 dB near the bottom of the range, so
one tick would be inaudible at the top and a jump at the bottom. A 0.5 dB step is
about the smallest change a listener hears, so every tick does something and
none of them startles an audience. The dial runs from -40 dB to +6 dB. +6 dB is
the highest step under the server's cap of 2.0 (+6.02 dB). Below -40 dB a track
is lost under a programme mix, and the way to silence it is mute, which keeps the
level to come back to.

A fast spin does not send one request per tick. The strip moves at once, and the
request goes a quarter of a second later with wherever the turns have reached.
Only one request is out at a time. A turn made while one is out is sent once,
when it returns, as the latest level.

## Development

```sh
npm ci
npm test          # vitest: the key mapping, the runtime, the client, the manifest
npm run coverage  # the same tests with lcov, read by SonarCloud
npm run typecheck # tsc --noEmit
npm run build     # bundles src/plugin.ts into com.polyemesis.streamdeck.sdPlugin/bin
                  # and writes ui/strings.js from the catalogs
npm run validate  # Elgato's validator (@elgato/cli) on the built folder
npm run pack      # validates again and writes dist/com.polyemesis.streamdeck.streamDeckPlugin
node scripts/icons.mjs   # redraws every icon under com.polyemesis.streamdeck.sdPlugin/imgs
```

### The contract with the server

Every route the plugin calls, and the token scope it needs, is listed in
`src/apiContract.json`. The client refuses a call that is not listed, and on a
read token refuses an admin route without sending it (the analytics read the
Viewers key paints from its 403 is marked `readTokenSends`). Adding a call means
adding its route there; `test/apiContract.test.ts` fails until you do, and
`internal/api/streamdeck_contract_test.go` then checks the server has the route,
reaches it with an API token, and needs that scope.

`test/contract/` holds the server's real answers, recorded from the handlers on a
seeded install. `test/contract.test.ts` holds the client and every key kind to
them, and `test/setup.ts` checks every fake answer in every test against their
schema: a field the server does not send fails the test that served it. Wrap a
deliberately malformed fake in `malformed()` (`test/support/contract.ts`), and
serve a recorded answer with `golden(name)` from `test/fakeInstall.ts`. When the
server's answers change on purpose, regenerate them from the repository root and
review the diff:

```sh
go test ./internal/api/ -run TestTheStreamDeckContract -update-streamdeck-contract
```

The end-to-end run drives the runtime against the built binary over HTTP, with
FFmpeg on both sides of a destination (RTMP only, so Homebrew's FFmpeg is
enough). From the repository root:

```sh
make build-go && (cd integrations/streamdeck && npm ci) && ./scripts/streamdeck-e2e.sh
```

CI runs validate and pack on every pull request and uploads the
`.streamDeckPlugin` as a workflow artifact. Each release attaches it, listed in
`SHA256SUMS`, with the manifest Version set from the tag: v0.12.3 packs as
0.12.3.0, so the Version committed in `manifest.json` is a development
placeholder. `.sdignore` in the plugin folder keeps OS clutter out of the package.

Before a release that changes the plugin, run the owner's
[hardware check](../../docs/STREAMDECK-HARDWARE-CHECK.md) on a real Stream Deck
and Stream Deck+.

The icons are drawn by `scripts/icons.mjs` from shapes, with no image library, and
the PNGs are committed. Each key action has eleven faces at 72 and 144 px, one per
state in `KEY_STATE` order (`src/render.ts`): a tile in the state colour with the
action's glyph in the corner, clear of the title. The tile colours are in
`scripts/keyPalette.mjs`, and so is each state's title colour. The plugin sets
only the title's text (`setTitle`). Stream Deck draws it in the `TitleColor` the
manifest gives the key's current state, and every key state sets one. Titles are
white, except on warn: that tile is the UI's bright `--warn` amber, with a
near-black title (`--background`) and a dark corner glyph. Live, held and restarted
take the hues of `--ok`, `--primary` and a burnt orange, darkened so a white title
reads at 4.5:1 or better everywhere on the tile. `test/keyContrast.test.ts` checks
that every manifest `TitleColor` matches the palette, and that every state colour
and every committed face gives its own title 4.5:1. Five states draw a status mark instead of the action glyph, so they
can never be mistaken for another state: **HALTED: DISK** (a drive, on crimson; only
the Record key uses it), **Needs admin token** (a padlock, on violet), and three
that only the Mute track key uses: **MUTED** (a crossed speaker, on red),
**Applied by restart** (a circular arrow, on orange) and **Not available** (a barred
circle, on grey). Every key action has every face, so the state indices line up
across actions. The action icons are white monochrome glyphs on transparent at 20
and 40 px. The category icon is the polyemesis bars mark from
`web/public/favicon.svg` in white on transparent at 28 and 56 px, and the plugin
icon (256 and 512 px) is the same mark in its own colours on its dark tile. Both dials
use the built-in `$B1` layout, so there is no encoder background image.

Strings live in `src/locales/*.json`, in the same fifteen locales the UI ships.
The inspector reads `ui/strings.js`, which the build generates from those files.
Stream Deck's own manifest localisation covers only de, en, es, fr, ja, ko,
zh_CN and zh_TW, and the manifest is still English-only.
