# Stream Deck

polyemesis has a plugin for the Elgato Stream Deck. Its keys show what each
destination is doing, start or stop destinations, and mute one track on one
destination. On a Stream Deck+, dials show the audio meters and set a track's
gain. On a Stream Deck Neo, the Infobar can show how the stream is doing. It talks to the install over the
[REST API](API.md) with a token you paste in, and it runs no media itself.

The plugin's source, and the notes for working on it, are in
[`integrations/streamdeck`](../integrations/streamdeck/README.md).

- [Requirements](#requirements)
- [Install](#install)
- [Pairing](#pairing) — a read token or an admin token
- [A self-signed certificate](#a-self-signed-certificate)
- [The keys](#the-keys)
- [Troubleshooting](#troubleshooting)

---

## Requirements

- **Stream Deck app 7.6 or later**, on macOS 12+ or Windows 10+. The plugin
  runs on the Node 24 runtime the app ships.
- **Which Stream Deck.** The keys work on the standard Stream Deck, the Mini, the XL and the
  Neo. The Stream Deck+ and + XL have those keys and also dials, which the Meter and Track gain
  actions, and Viewers on a dial, need. **Stream status** goes on the Neo's Infobar and nowhere
  else. The Stream Deck Pedal has no screen, so nothing on it shows state.
- **A polyemesis install from this release or later.** The plugin relies on
  `GET /api/v1/auth/connection`, `GET /api/v1/destinations/stop-impact`,
  `GET` and `POST /api/v1/recording`, the `feed` field on
  `GET /api/v1/levels`, and, for the Mute track key and Track gain dial,
  `POST /api/v1/destinations/{id}/tracks/{track}/gain` along with the
  `GET /api/v1/destinations` and `GET /api/v1/source` reads. An older install does not have them, and Test
  connection fails against it.
- **HTTPS to the install**, unless the plugin runs on the same machine. The
  plugin refuses a plain `http://` address for any host but `localhost`,
  `127.0.0.1` or `::1`, because the token is a bearer credential.

## Install

Every release since 0.12.0 attaches the packaged plugin,
`com.polyemesis.streamdeck.streamDeckPlugin`, to its
[GitHub release](https://github.com/rainmanjam/polyemesis/releases). Download
the one from the release your install runs and open it; the Stream Deck app
installs it.

To build it from the repository instead, you need Node 24 and npm, and Elgato's
Stream Deck CLI (`npm install -g @elgato/cli`).

```sh
cd integrations/streamdeck
npm ci
npm run build
streamdeck link com.polyemesis.streamdeck.sdPlugin
```

`npm run build` bundles the plugin into
`com.polyemesis.streamdeck.sdPlugin/bin`. `streamdeck link` installs that
folder into the Stream Deck app. The **Polyemesis** category then appears in
the app's action list. After a rebuild, `streamdeck restart
com.polyemesis.streamdeck` reloads it.

## Pairing

The plugin keeps one server address and one token for every key. They are
stored in the plugin's global settings and never in a key's own settings, so
the token does not travel with a profile export.

1. **Create a token.** In polyemesis, open **Settings** and create an API token.
   Choose the scope by what the deck will do:

   | Scope | What the plugin can do with it |
   |---|---|
   | `read` | Show state: destination faces, the failover source, the Record switch, the meters. A key that would change something shows **Needs admin token**, and the plugin sends no write request at all. |
   | `admin` | Everything above, and start, stop, Go live, Record, Routing preset, Failover, Mute track and Track gain. |

   An admin token can do anything the signed-in operator can, through the API,
   not only what the keys do. If the deck only has to show state, give it a read
   token. [MONITORING.md](MONITORING.md#automation) has the token rules.

2. **Paste it.** In the Stream Deck app, drag any polyemesis action onto a key
   and open its settings. Enter the **Server address** (for example
   `https://stream.example.com`) and paste the **API token**.

3. **Press Test connection.** The plugin calls `GET /api/v1/auth/connection`,
   which answers for the pasted token only: its name, its prefix, its scope,
   and whether it is admin. The inspector shows **Connected**. With an admin
   token it also says that the token can start and stop destinations.
   Settings in polyemesis has the same Test connection check for a token you
   are about to hand to a device.

4. **Bind each key.** On an install with more than one programme, enter the
   **Programme ID** a key acts on. Leave it empty on a single-programme
   install. A Destination or Stop destination key also takes a
   **Destination ID**. A Routing preset key picks its preset from the list the
   install serves.

## A self-signed certificate

An install in `selfsigned` TLS mode signs its own certificate with a local CA,
and the plugin will not trust it until you give it that CA. The plugin never
switches certificate verification off.

1. Download the CA from the install: `https://<install>/api/v1/tls/ca`. The route
   needs no sign-in, for the same reason the browser needs it before the login
   page will load.
2. Paste the whole PEM, including the `BEGIN` and `END` lines, into the
   **Certificate (optional)** field and press **Test connection** again.

The pasted CA is added to the roots the plugin itself trusts, alongside the
public ones that ship with Node. It is not installed into the operating
system's trust store, and it affects no other program. Leave the field empty
for an install with a publicly trusted certificate.

[TLS.md](TLS.md#trusting-the-self-signed-ca) covers the CA itself and
[what trusting it grants](TLS.md#what-trusting-the-ca-grants).

## Starter layout

The plugin comes with a ready-made page for each Stream Deck of a fixed size,
listed below. Stream Deck Mobile and Virtual Stream Deck have none, because you
choose their size yourself: add the keys you want from the action list.

The Stream Deck app offers it the first
time you install the plugin, and not when you update from a version without it.
After an update, remove the plugin in the app's settings and install it again;
note your server address, your token and your polyemesis keys first, because
removing the plugin can clear them. It does not switch your deck to it, so installing never
changes what is on a deck during a show: pick the **Polyemesis** profile
yourself when you want it.

| Deck | Ready to use | Left for you to fill in |
| --- | --- | --- |
| Stream Deck (15 keys) | Viewers, Go live, Record, Stop all, Failover | five Destination keys (top row) |
| Stream Deck Mini | Viewers, Go live, Record, Stop all, Failover | one Destination key |
| Stream Deck XL | Viewers, Go live, Record, Stop all, Failover, Dump delay (every delayed destination) | eight Destination, four Mute track and four Routing preset keys, and a Chat poll key; the bottom row is empty |
| Stream Deck + | Go live, Record, Stop all, Failover; Meter and Viewers dials | four Destination keys, two Track gain dials |
| Stream Deck + XL | Viewers, Go live, Record, Stop all, Failover, Dump delay (every delayed destination); Meter and Viewers dials | nine Destination, four Mute track and four Routing preset keys, a Chat poll key, four Track gain dials; the bottom row is empty |
| Stream Deck Neo | Viewers, Go live, Record, Stop all, Failover | three Destination keys; the Infobar is empty |
| Stream Deck Pedal | none | three Mute track pedals |
| Stream Deck Studio | Viewers, Go live, Record, Stop all, Failover | twelve Destination, four Mute track and four Routing preset keys, two Track gain dials |
| Corsair Galleon 100 SD | Viewers, Go live, Record, Stop all, Failover; Meter dial | five Destination keys, one Track gain dial |

The keys work once the plugin is [paired](#pairing). To fill in a blank key or
dial, select it in the Stream Deck app and choose the destination or track.

## The keys

A stop is a **hold**, because stopping a YouTube destination ends its broadcast
for good. Press and hold for 1.5 seconds. The key loads the count of YouTube
broadcasts the stop would end when you press it, and releasing early cancels.
Every other key acts on a tap, except Routing preset, which is also a hold, and Chat poll, which is held to end a running poll.

| Action | Tap or hold | What it does | Needs |
|---|---|---|---|
| **Destination** | Tap | Shows one destination's live state. Tapping starts it when it is off, and retries it when it shows **Failed**, or **Held** after repeated quick rejections (the console's Retry). Any other state ignores the tap. See [Destination taps](#destination-taps). | Read to show; admin to start or retry |
| **Go live** | Tap | Starts every destination on the key's programme. | Admin |
| **Stop all** | Hold | Stops every destination on the key's programme. Shows how many YouTube broadcasts the stop would end. If that count cannot be loaded, it refuses. | Admin |
| **Stop destination** | Hold | Stops one destination. Shows whether the stop would end a YouTube broadcast, read from the server for that destination. It refuses if the count cannot be loaded or the destination is not the key's own. | Admin |
| **Record** | Tap | Shows the install-wide recording switch and toggles it. Recording is one switch for every programme, so this key takes no programme. Stopping a recording ends no broadcast, so it is a tap. | Read to show; admin to switch |
| **Routing preset** | Hold | Applies a routing preset to every destination on the key's programme and saves it, as a save in the routing editor does. See [Routing preset](#routing-preset). | Admin |
| **Failover** | Tap | Shows which source is on air: primary, backup, playlist or slate. Tapping hands control back to automatic. | Read to show; admin to switch |
| **Mute track** | Tap | Mutes or unmutes one track on one destination. See [Track mute and the gain dial](#track-mute-and-the-gain-dial). | Read to show; admin to switch |
| **Chat poll** | Tap to start; hold to end | Starts the [chat poll](POLLS.md) set on the key: a question, 2 to 6 options (one per line) and a duration. While it runs the key shows **Poll on** with the votes so far and the time left, then **Counting** while the last votes are judged. Hold it to end the poll early. Install-wide, so it takes no programme. | Admin |
| **Viewers** (key or dial) | — | The audience across every platform, or one platform's (YouTube, Twitch, Kick or the public player) chosen in the key's settings, from the install's [cross-platform analytics](API.md#cross-platform-analytics) (`GET /api/v1/analytics/live`). Shows **Off air** while no destination is running. A count a platform does not report shows **Not reported**, never 0; a total from a tick at which a platform failed shows **Partial** with the count of the rest. On a dial the strip shows the platform and its count. Install-wide, so it takes no programme. A read token shows **Needs admin token** on a key and **Admin only** on a dial: the route names the operator's connected channels, so it is admin-only. | Admin |
| **Stream status** (Neo Infobar) | — | Display only, for the chosen programme, or every programme when **Programme ID** is blank. Line 1: how many destinations are live out of those switched on or still sending ("3 of 4 live"), or **Off** when none is. A destination airing its delay tail is counted but not live. Line 2: the most serious problem, named with its destination ("Kick: Key rejected"), judged as on the Destination key, so a failed or held destination comes before one that is reconnecting, and that before one that is starting. With no problem it shows the viewer total, worded as on Viewers. A long name is shortened; the cause is not. Shows **Not paired**, **Unreachable** or **Token refused** as the keys do. It never sends a change to the install. | Read; admin for the viewer total |
| **Meter** (dial) | — | The loudest channel on the key's programme, read from `GET /api/v1/levels` five times a second. | Read |
| **Track gain** (dial) | Turn, push, touch | One track's gain on one destination. See below. | Read to show; admin to change |

### Track mute and the gain dial

The **Mute track** key and the **Track gain** dial each act on one audio track
of one destination. Both call `POST /api/v1/destinations/{id}/tracks/{track}/gain`
([API.md](API.md)), and both need an admin token to change anything.

**Binding.** In the key's settings, pick the programme, then a destination on
it, then a track. Only the tracks in that destination's selection are offered,
because the server takes no level for any other. A track is named by its label
from the install's Settings, by its title, or by its number.

**What they show.** Both show the level the install has *stored*, read on the
same two-second tick as the other keys, so a mute made in the UI or over the API
shows on the deck too. A tap or a push reads the level fresh first, so it flips
what the install has now, not what the key last showed.

**The Mute track key.** It shows **MUTED** (a crossed speaker, on red) or
**Unmuted**. Tap to switch.

**The Track gain dial.** It needs a Stream Deck+.

| Control | Does |
|---|---|
| Turn | 0.5 dB a step, from -40 dB to +6 dB |
| Push | Mute or unmute |
| Touch the strip | Back to 0 dB |

The strip shows the destination and track, the level in dB, and a bar. The dial
steps in decibels, not linear gain, so every tick is an audible change and none
is a jump. +6 dB is the highest step under the server's cap of 2.0 (+6.02 dB). To
silence a track, mute it: the level it had is kept for when you unmute. A fast
spin sends one request a quarter of a second after the turning stops, not one
per tick.

**How a change applied.** After a change, the key shows for three seconds which
way it reached the output:

- **Applied live.** The running FFmpeg took the new level. Viewers hear the
  change and nothing else.
- **Applied by restart**, with the server's reason, on an orange face with a
  circular arrow. The destination was restarted to take the level, so viewers
  saw a reconnect. **A Windows server always restarts**, because live level
  changes have no verified path there. A destination that is not running stores
  the level, and the reason says it takes effect when the destination starts.

The dial shows a restart the same way, and how a push applied, but it does not
flash Applied live on every step of a turn.

**When they do nothing.**

| Face | Why |
|---|---|
| **Not available** (a barred circle, on grey) | The destination passes its audio through unchanged (audio copy), so there is no level to set. Also shown, with the server's reason, for a change the server refused |
| **matrix: use UI** (dial only) | A matrix mix sets its gain per cell, and the server refuses a track gain there. Turning and touching send nothing. A push still mutes, and so does the Mute track key |
| **Track not in mix** | The track is no longer in the destination's selection |
| **Needs admin token** | The token is `read` |
| **NO FEED** (dial only) | The install is unreachable, or its stored levels could not be read. The dial never holds an old level on screen |

How the server applies a level live is in
[HOT-RELOAD.md](HOT-RELOAD.md#live-per-track-gain-and-mute-the-stdin-command-channel).

### Destination taps

A tap on a Destination key does what the key's face asks for, and nothing in any other state.
Stopping is the Stop destination key's job, so a tap never takes a destination off the air.

| The key shows | A tap |
|---|---|
| **Off**, or **Draining** (stopped, its delayed tail still airing) | Starts the destination (`POST /api/v1/destinations/{id}/start`), as before |
| **Failed**, with its cause | Retries it: the console's Retry, `POST /api/v1/destinations/{id}/restart`. The key re-reads the server straight away rather than waiting for the next poll, and shows what it reports: amber **Starting**, then **Live**, or **Failed** again with its reason |
| **Held** after repeated quick rejections | Retries it the same way. The retry lifts the hold: the server starts a fresh attempt and drops the old rejection count |
| **Live** (whatever its second line says), **Starting**, **Reconnecting**, **Stalled**, **Buffering** | Nothing |
| **Held** for the whole programme (`destinationHold`, such as waiting for the ingest probe: no destination has a process yet) | Nothing: there is no failed process to retry |
| **Other programme** | Never a retry: the key does not restart a destination of another programme |

Both need an admin token; a read token shows **Needs admin token**. A refused retry shows
the key's alert. A tap on the same destination while a retry is out, or within 4 seconds of one, is ignored,
from this key or any other, so a double tap sends one retry instead of restarting the attempt
the first tap began.

### Routing preset

Holding a Routing preset key applies its preset to every destination on the
key's programme, through `POST /api/v1/routing/presets/{preset}/apply`. The
server saves the preset on each destination, as a save in the routing editor
does, and reports back what happened to each one:

- **Live where it can be.** A destination whose mix changes only in levels gets
  the change live. A destination whose audio graph changes restarts. A
  destination the preset does not change keeps running. No other destination
  restarts.
- **Your mutes and music guards stay.** A muted track stays muted, and a role
  kept out of the mix (the music guard) stays out. To lift either, use the
  routing editor.
- **Some destinations are skipped.** A destination that copies its audio has no
  mix to replace, so it is left as it is. A stopped destination keeps the
  preset for its next start.
- **The pickers follow the track roles.** "No music", for example, drops the
  track marked as music on the programme's source, the same as the routing
  editor.
- **Nothing is saved unless every destination can take it.** If one
  destination cannot take the preset, for example because a music guard would
  leave it silent, the server saves nothing.
- **Only the mix changes.** A stop, a start or a key refresh that lands while
  the preset is being applied is kept.

The key shows **Applied to N** and the OK mark when the preset was saved on N
destinations. It shows the alert instead if no destination took the preset. If
the preset was saved but the running pipeline could not be updated to match, it
shows both the count and the alert.

Before this route existed, the key sent `POST /api/v1/routing/presets/{preset}`.
That route only compiles a preset and saves nothing, so the key showed OK while
nothing changed.

### What the faces mean

**Destination**

A destination key says which destination it is, in words. The destination's
own name (as you named it in the console) sits at the top of the key, as large
as fits; under it, in smaller type, is the platform's name (YouTube, Twitch,
Kick, Facebook or X). That second line is left off when the name already
contains the platform's name, in any capitals ("Twitch main"; on X, any name
with an "x" in it), and a custom RTMP destination, or any other platform, has
none. No platform logo or icon is drawn. The state and its reason are the lines
below. A long name is shrunk, then cut with an ellipsis. When the state needs
four lines, the platform's name is left off and the destination's name is drawn
smaller; with five there is no room for either. The words are shown only while
the key shows that destination's own state: **Not set up**, **Not found**, **Other
programme**, an unreachable install and the **Needs admin token** padlock show
the plain face. There is no need to type a title on the key.

| Face | Meaning |
|---|---|
| Live | The destination's process is running and has sent video or audio. Until it has, the key says **Starting**, or **Reconnecting** with the cause when the last attempt was refused |
| Live, with **Vertical half failed** | A YouTube destination with a vertical half (#7): its 9:16 copy has failed. The key still says Live for the horizontal half, which keeps running |
| Live, with **Vertical half down** | The vertical half is stopped while its horizontal half is on air (#7). Start it from the dashboard sub-row |
| Starting, Reconnecting | Coming up, or retrying after a drop |
| Stalled | Running, but not making progress |
| Failed | Stopped on an error. The second line names the cause the server classified (**Key rejected**, **Not ready**, **DNS failed**, **Refused**, **Timed out**, **TLS failed**, **Codec rejected**, **Unknown**, with FFmpeg's own line in the key's settings), or **Key changed** when the connected account reports a different stream key |
| Held | The server stopped retrying after repeated quick key or codec rejections. Tap the key, or press Retry on the destination card, to try again |
| Live, Upload slow | Running, but delivering slower than realtime |
| Off | Not running |
| Stop warning | The last stop timed out and the process was killed without being seen to exit, so it may still have been publishing; the detail says why |
| Backup down | The destination's redundant feed is not running |
| Not set up | No destination is chosen for the key yet |
| Not found | The destination ID names nothing on this install |
| Other programme | The destination belongs to a programme other than the key's |

**Everything the server reports about a destination's stream.** A key can have
several issues at once. The key shows the most severe one and adds **+N** to its
line for the rest. The top line is always the destination's true state, so a red
**Reconnect account** on a destination that is on air still says **Live**.

Every face below, with its colour and where the server gets it. The rows are in
order of severity: the higher row wins.

| Rank | Face (top line, second line) | Colour | Shown when | The server's source |
|---|---|---|---|---|
| 1 | **Held** | Accent | The server stopped retrying after repeated quick rejections | `destinationHold`, `reason.held` |
| 2 | **Failed**, then the cause | Red | The process gave up on an error | `process.state`, `reason.cause` |
| 2 | **Key changed**, under the state | Red when failed, amber when reconnecting | The connected account reports a different stream key | `reason.keyChanged` |
| 3 | **Reconnect account**, under the state | Red | The connected account has expired or keeps failing to refresh. Also shown on a key that is off, because going live would fail | `accountHealth`: `expired` or `refreshFailing` |
| 4 | **Stalled** | Amber | Running, but its output stopped moving | `stalled` |
| 4 | **Reconnecting** (or **Reconnecting ×N** in a storm), then the cause | Amber | Retrying after a drop | `process.state`, `reason`, `restartStorm` |
| 5 | **Account expiring**, under the state | Amber | The connected account cannot refresh and expires within a day | `accountHealth`: `expiring` |
| 6 | **Live**, **Reconnecting ×N** | Amber | More than 5 restarts in 15 minutes, the threshold of the `PolyemesisDestinationRestartStorm` alert | `restartStorm` |
| 7 | **Live**, **Dropping frames** | Amber | At least 1% of the frames in the last 10 seconds were dropped | `droppingFrames` |
| 8 | **Live**, **YouTube: poor** | Amber | YouTube rates the stream `bad`, or reports an error-severity configuration issue | `platformHealth` |
| 9 | **Live**, **On backup source**, **On playlist** or **On slate** | Amber | The destination's programme is not on its primary | `failover.active` |
| 9 | **Live**, **Source degraded** | Amber | The programme's primary link is measured degraded. The line beneath is the server's measurement | `failover.degraded` |
| 10 | **Live**, **Upload slow** | Amber | Running, but delivering slower than realtime | `reason.cause`: `upload_too_slow` |

**Where the boundary falls, and why.** A failure that waiting will not fix
outranks the account: **Held**, **Failed** (the server gave up), and **Key
changed** (it names the fix). A destination that is still retrying (stalled, or
reconnecting with a cause) ranks below **Reconnect account**. During a restart
storm, the destination is up for a few seconds, then between runs, then up
again. If the reconnect outranked the account, the key would flip between red
and amber on every cycle. The account is the problem that persists, and often
the cause, so the key holds red **Reconnect account** through the whole storm
until the account is fixed. The top line still says what the destination is
doing at that moment, and the storm stays in the **+N** count. **Account
expiring** is a warning about tomorrow, so it stays below anything happening now.

Dropped frames and the platform's verdict apply only while the destination is running. The source applies while it is running or reconnecting, because it persists across the destination's restarts.

**The key's settings list every current issue.** A key cannot be hovered. Open
the key's settings in the Stream Deck app to see **Current issues**: every issue,
most severe first, with the server's own words, then any warning. The plugin
sends the list it last painted, so opening the settings adds no request to the
install.

The plugin makes no new requests for any of this. It reads every field from the
`GET /api/v1/status` it already polls. Some notes on where the fields come from:

- **Restart storm.** The supervisor keeps the time of each respawn for 15
  minutes. `process.restarts` counts for the life of the process, so it cannot
  say "now".
- **Dropping frames.** Judged on a 10-second window, not on FFmpeg's cumulative
  count. A destination that dropped a burst at its start is not dropping now.
  Only dropped frames count. Duplicated frames mean the source is short of
  frames, which is the source's problem, not the upload's. FFmpeg drops frames
  only where it encodes. A destination copies its video, so the reading comes
  from the rendition (shared encode) that feeds it, or from an expert-mode
  destination that re-encodes. A destination that passes its source's video
  straight through never shows this face. Its slowness shows as **Upload slow**
  instead.
- **Account.** The same state as the account chip in the destination dialog,
  from the same derivation. The status carries only the state word. The refresh
  error stays on `GET /platforms/accounts`, which needs an admin token.
- **YouTube: poor.** Read from YouTube's `liveStreams` `healthStatus`, through
  the destination's connected account, read-only. It is read only for a YouTube
  destination that is delivering and has a connected account. A destination with
  a pasted key has no token to ask with. The read happens at most once every 5
  minutes per destination, and one read answers for every destination on the same
  channel for 4 minutes, so a channel is read at most 360 times a day. Google
  does not publish the quota cost of the Live Streaming reads. At the usual 1
  unit per read, that is under 4% of a project's 10,000 daily units. These reads
  are not counted in the chat pane's quota pacing. `noData`, `ok` and `good`
  show nothing. In YouTube's order, `good` is better than `ok`.
- **Twitch has no stream-health API,** so a Twitch destination never shows a
  platform face. Neither does Facebook, Kick or a custom RTMP target.
- **Source.** Shown on every destination of the programme, not only on the
  Failover key. A key with no Programme ID reads the default programme's
  failover. The plugin places it only on destinations of that programme, never
  on another programme's. **Source degraded** needs a server with degraded-link
  failover. On an older server the field is absent, and the face never shows.

**Stop keys:** **Hold to stop**, then **{n} YouTube will end** or **No YouTube
broadcasts** once the count has loaded. **Count unavailable** means the stop
was refused because the count could not be read.

**Record:** **Recording**, **Record off**, **Not running** (switched on, but no
recorder is up, for example because no programme has started), or **HALTED:
DISK** with the reason, when the free-space floor has stopped the recorder.
HALTED: DISK has its own image, a drive on crimson.

**Routing preset:** **Hold to apply**, **Applying**, **Applied to N** for a
moment after a hold, or **No ingest** when the install has no programme to apply
it to.

**Failover:** **Primary on air**, **Backup on air**, **Playlist on air**,
**Slate on air**, **Primary degraded**, or **No feed info**. **Primary degraded**
is the warning face for a primary that
[degraded-link failover](LINK-HEALTH.md#degraded-link-failover) judges degraded
but had nowhere to switch to. The detail line says what was measured. When the
link did send another source on air, that source's face carries the selector's
`degraded: …` reason.

**Meter:** a bar from -60 dBFS to full scale, **QUIET** at digital silence, or
**NO FEED** when the server says the feed is not live. The plugin does not
judge freshness itself. It draws what `feed` says: `none` before any reading,
`stale` once readings stop.

## Troubleshooting

| On the key or in the inspector | Cause | Fix |
|---|---|---|
| **Not paired** | No server address or token saved | Open any polyemesis action's settings and pair it |
| **Token refused** | The install answered `401`: the token is wrong, revoked or expired | Mint a new token in Settings and paste it. A refused token is not retried on its own |
| **Unreachable** | Nothing answered within 5 seconds, or a status read failed | Check the address and the network. The plugin retries every 2 seconds, and a key never keeps a green face while the install is down |
| **Unreachable**, and Test connection adds "the server's certificate is not trusted; paste the install's CA" | The install's certificate is signed by a CA the plugin does not trust | Paste the install's CA, as in [A self-signed certificate](#a-self-signed-certificate) |
| **Needs admin token** (a padlock, on violet), or **Admin only** on a dial | The key changes something and the token is `read` | Pair with an admin token, or keep the read token and use the key for state only |
| "Use https:// for the server" | A plain `http://` address for a host other than this machine | Use the install's `https://` address |
| **Not set up** on a key or dial | Its destination, track or preset has not been chosen | Click it in the Stream Deck app, then enter the Destination ID, or choose the track or preset |
| **Not found** or **Other programme** on a Destination key | The Destination ID or Programme ID does not match the install | Correct the IDs in the key's settings |
| **Reconnect account** on a Destination key | The destination's connected account has expired, or its token refresh keeps failing | Reconnect the account in Settings → Platforms. The key clears within about 15 seconds |
| **+N** after a Destination key's line | The destination has N more issues than the one shown | Open the key's settings: **Current issues** lists them all |
| **Count unavailable** on a stop key | The YouTube count could not be loaded, so the stop was refused | Use the polyemesis UI to stop, or retry once the install answers |
| **NO FEED** on the dial | The meters have no current reading: no ingest, the meter sidecar is down, or the wrong programme | Check the source in polyemesis; on a multi-programme install, check the dial's Programme ID |
| "The preset list could not be loaded." | The preset list request failed | Test the connection, then reopen the key's settings |

A key never shows a cached Live face while the install is unreachable: a failed
status read drops the cache and the key paints Unreachable.

## See also

- [integrations/streamdeck/README.md](../integrations/streamdeck/README.md) —
  building, testing and the icon set
- [API.md](API.md) — the routes the plugin calls
- [TLS.md](TLS.md#trusting-the-self-signed-ca) — the install's CA
- [OBS.md](OBS.md) — the encoder side
