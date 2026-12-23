# polyemesis

**Stream once. Send every platform its own audio mix.**

[![ci](https://github.com/rainmanjam/polyemesis/actions/workflows/ci.yml/badge.svg)](https://github.com/rainmanjam/polyemesis/actions/workflows/ci.yml)
[![Go 1.27](https://img.shields.io/badge/go-1.27-00ADD8?logo=go&logoColor=white)](go.mod)
[![Docker](https://img.shields.io/badge/docker-rainmanjam%2Fpolyemesis-2496ED?logo=docker&logoColor=white)](https://hub.docker.com/r/rainmanjam/polyemesis)
[![Licence: MIT](https://img.shields.io/badge/licence-MIT-green.svg)](LICENSE)

[Website](https://polyemesis.com) · [Quickstart](docs/QUICKSTART.md) · [98-second tour](https://polyemesis.com/tour/) · [Docs](docs/README.md) · [Discussions](https://github.com/rainmanjam/polyemesis/discussions)

[![Demo: a match feed arrives with five commentary languages and the crowd on separate tracks. Each YouTube channel is given one language plus the crowd, then one click starts all five.](docs/media/social/readme-demo.gif)](https://polyemesis.com/tour/)

polyemesis is a free, self-hosted restreaming server for OBS and other encoders.
Send it one stream with your audio on separate tracks, then choose which tracks
each destination hears. Keep the music on Twitch and off YouTube, or give every
channel its own commentary language, all from one upload.

- **One upload, many platforms.** YouTube, Twitch, Kick, Facebook, X, Instagram
  and any RTMP or SRT address.
- **A different mix for each.** Tick the tracks a destination gets, or set exact
  levels in a mix matrix.
- **Light on the server.** Video is copied, not re-encoded: roughly 4% of one CPU
  core per destination.

## Quick start

One command. FFmpeg and SRT are already in the image:

```bash
docker run -d --name polyemesis \
  -p 8080:8080 -p 6000:6000/udp -p 1935:1935 \
  -v polyemesis-data:/data \
  rainmanjam/polyemesis:latest
```

Open <http://localhost:8080> and create the admin account on the first-run
screen. It asks for the one-time **setup code** the server prints at startup:
`docker logs polyemesis` shows it, and it is saved in `/data/setup-code`.

> Note the `/udp` on port 6000. SRT is UDP, and omitting the suffix is the
> classic reason an ingest silently receives nothing.

Next: [add a source and a destination](docs/QUICKSTART.md), then
[set up OBS to send separate tracks](docs/OBS.md).

<details>
<summary><b>Build from source, and other ways to install</b></summary>

Or build from a clone — you need Go 1.27.0+, Node 20.19+/22.12+ and FFmpeg:

```bash
git clone https://github.com/rainmanjam/polyemesis
cd polyemesis
make build            # builds the UI, embeds it, produces ./polyemesis
./polyemesis -data ./data
```

Then follow [docs/QUICKSTART.md](docs/QUICKSTART.md), from install to a first
stream. Per-platform installation, service files and the GPU images are in
[docs/INSTALL.md](docs/INSTALL.md).

</details>

## The problem it solves

Live platforms take **one stereo audio stream**. If you stream with music, a
co-host or more than one language, you normally pick one mix for everyone, or run
several encoders and upload the same video several times. Pick wrong and the
Twitch VOD is muted or the YouTube stream gets a claim.

OBS can send one extra track, the VOD track, but only to a service that supports
it, and it is a track it *selects*, not a mix it builds.

polyemesis takes one SRT stream with up to 32 audio tracks and builds a stereo mix
for each destination:

![One stream in, a different mix out of each. A routing panel: YouTube gets mic and co-host with no music, Twitch gets mic, music and co-host, the same upload also goes out as a VOD mix without music, and a podcast destination gets the mic alone — each with its own loudness after mixing.](docs/media/social/card-a.png)

## What you can do with it

| You want to | polyemesis |
|---|---|
| Play music on Twitch and keep it off YouTube | Leaves the music track out of one destination. [Audio routing](docs/AUDIO-ROUTING.md) |
| Broadcast in several languages | Sends each channel its own commentary track plus the crowd. [Audio routing](docs/AUDIO-ROUTING.md) |
| Check that the clean mix really is clean | Shows live meters for every channel of every track, before you go live |
| Change a level without dropping the stream | Mutes a track or changes its gain while live. [Live levels](docs/HOT-RELOAD.md#live-per-track-gain-and-mute-the-stdin-command-channel) |
| Stay on air when your connection drops | Switches to a standby ingest or a generated slate |
| Read and moderate every chat in one place | Brings YouTube, Twitch, Facebook and Kick chat together. [Connecting platforms](docs/CONNECTING-PLATFORMS.md) |
| Run it from a Stream Deck | Starts, stops, mutes and shows live state. [Stream Deck](docs/STREAM-DECK.md) |
| Turn a stream into shorts | Transcribes recordings, suggests highlights and exports vertical clips. [Clips](docs/CLIP-PUBLISHING.md) |

<details>
<summary><b>Every feature, with links to the docs</b></summary>

- **Per-destination audio routing** — the differentiator. Checkbox-per-track
  simple mode, or a full channel-to-output mix matrix with a gain per cell.
  [→ AUDIO-ROUTING.md](docs/AUDIO-ROUTING.md)
- **Live track mute and gain.** Muting a track on one destination, or changing
  its gain, is sent to that destination's running FFmpeg, so the platform
  connection stays up. FFmpeg must confirm the change; if it refuses or does not
  answer within two seconds, the destination restarts and says why. A matrix
  cell's gain, a track added or removed, and anything else that changes the
  command line still restart, and on Windows every level change restarts,
  because the live path is not verified there.
  [→ HOT-RELOAD.md](docs/HOT-RELOAD.md#live-per-track-gain-and-mute-the-stdin-command-channel)
- **Video is copied, not re-encoded.** `-c:v copy` on every destination, so CPU
  cost is nearly independent of resolution. Only audio is decoded, mixed and
  re-encoded to AAC.
- **Shared video renditions** for platforms that will not take your source: one
  encode feeds every destination that selects it, ref-counted so an unused tier
  costs nothing — and it re-encodes **video only**, so audio still routes per
  destination. [→ RENDITIONS.md](docs/RENDITIONS.md)
- **SRT multitrack ingest** (up to 32 AAC tracks; six is what OBS sends), addressed by token on a single
  port, with RTMP as a single-track fallback — also one port, addressed by
  stream key, and equally unlimited in how many sources it carries.
  [→ OBS.md](docs/OBS.md)
- **Live audio meters** for every channel of every track — how you verify the
  clean track really is clean, *before* going live.
- **No configured cap on destinations**: RTMP(S), SRT, or local file, each
  independently startable with auto-reconnect and exponential backoff. There is
  no limit in the software; upload bandwidth and CPU are the real ones, at
  roughly 4% of one core per destination.
- **Platform sign-in** for YouTube, Twitch, Facebook and Kick, with chat and
  metadata push where the API allows it. TikTok signs in for clip publishing.
  X sign-in, go-live and chat are built and on by default; set
  `POLYEMESIS_X_LIVESTREAM=0` to switch them off. Instagram Live streams with a
  persistent key pasted from instagram.com; you click Go live in Instagram,
  and each live video runs up to an hour. [→ PLATFORMS.md](docs/PLATFORMS.md),
  and [→ CONNECTING-PLATFORMS.md](docs/CONNECTING-PLATFORMS.md) for setup end to end
- **YouTube go-live broadcasts, made for you.** A YouTube destination linked to
  a connected account gets its own broadcast when it goes live, opened before
  video flows and bound to the stream that holds your stored key, so the key
  never changes. polyemesis ends it when you switch the destination off, reads
  chat from it, and shows YouTube Studio's upcoming events in the schedule
  calendar. Turn it off per destination to use Studio's Stream now instead.
  [→ PLATFORMS.md](docs/PLATFORMS.md#youtube-go-live-broadcasts)
- **A fresh Facebook live video on every start.** A destination linked to a
  connected Facebook account fetches a new live video each time it starts, so a
  stop and start never reuses a finished video's key.
  [→ PLATFORMS.md](docs/PLATFORMS.md)
- **Chat that sends only to platforms that are live.** A message from the chat
  composer or `POST /chat/send` goes by default only to the chats whose platform
  is on air; pick others, or send to all, when you want them.
  [→ CONNECTING-PLATFORMS.md](docs/CONNECTING-PLATFORMS.md)
- **Chat moderation on all four** — delete, ban, timeout, and a moderator user
  card showing what one person has said across every platform at once, which no
  single platform's own tooling does.
- **Overlays on renditions** — an image watermark and a line of burnt-in text,
  sized and placed as percentages of the frame so one setting is right on a
  landscape tier and a vertical one alike. [→ RENDITIONS.md](docs/RENDITIONS.md)
- **Failover** with a standby ingest, a generated slate, and a source selector
  that switches without restarting a single destination.
- **OBS bridge.** OBS starting and stopping a stream starts and stops the
  destinations you picked, and a scene change applies a routing preset, over
  obs-websocket or a script inside OBS. [→ OBS-BRIDGE.md](docs/OBS-BRIDGE.md)
- **Stop on ingest loss, for any encoder.** Opt in per programme and, if neither
  the primary nor the backup ingest arrives for the wait you set (two minutes by
  default), its live destinations stop instead of airing dead video. It watches
  the video arriving, not the connection to OBS, so it covers OBS, vMix,
  hardware encoders and IRL backpacks over SRTLA. Off until you turn it on.
  [→ OBS-BRIDGE.md](docs/OBS-BRIDGE.md#stop-on-ingest-loss-the-fallback),
  [→ SRTLA.md](docs/SRTLA.md#if-the-backpack-goes-quiet)
- **Post-production**: segmented multitrack recording with retention, a job
  queue, Whisper transcription with full-text search, and a clip editor that
  suggests highlights, exports 9:16 vertical shorts with burned-in captions,
  and posts to YouTube Shorts or TikTok when you click Publish (TikTok posts
  stay private until TikTok audits the app).
  [→ CLIP-PUBLISHING.md](docs/CLIP-PUBLISHING.md)
- **Live captions** — one audio track of a programme is transcribed on your
  own machine and sent inside the Twitch stream, to YouTube's caption ingestion
  (provisional), and as a Captions track on the public player, or burned into
  a rendition. [→ CAPTIONS.md](docs/CAPTIONS.md)
- **Cross-platform audience** — viewer counts from YouTube, Twitch, Kick and
  the public player, live on the Dashboard and as a report per stream, with
  CSV, Prometheus and MQTT exports. [→ MONITORING.md](docs/MONITORING.md#cross-platform-viewers)
- **Broadcast delay** — hold one destination back by up to 15 minutes; every
  other destination is unaffected. [→ BROADCAST-DELAY.md](docs/BROADCAST-DELAY.md)
- **Prometheus metrics** and in-process alert rules with webhook delivery.
  [→ MONITORING.md](docs/MONITORING.md)
- **A stream timeline** on the Monitoring page: failovers, destinations going
  down, recovering or falling behind, and ingest loss, newest first, kept for
  30 days. [→ MONITORING.md](docs/MONITORING.md#the-stream-timeline)
- **A Stream Deck plugin.** Keys show each destination's state and start it,
  go live, hold to stop one destination or all of them (with a count of the
  YouTube broadcasts the stop would end), switch recording, apply a routing
  preset, hand failover back to automatic, and mute one track on one
  destination. On a Stream Deck+, one dial shows the meters and another sets a
  track's gain. On a Stream Deck Neo, the Infobar shows how many destinations
  are live and the worst problem. Needs the Stream Deck app 7.6 or later. A read token shows state; the controls that change something
  need an admin token.
  [→ STREAM-DECK.md](docs/STREAM-DECK.md)
- **Lifecycle webhooks** — a signed POST the moment the stream starts or stops,
  or a destination goes up or down. One delivery per transition, in order, so a
  script can act on it; alerts coalesce for a human, these deliberately do not.
  [→ HOOKS.md](docs/HOOKS.md)
- **Most settings apply without dropping anything.** The dividing line is
  mechanical — a value that reaches an FFmpeg command line replaces the process
  that runs it, and a value that does not is delivered to the process still
  running. A destination's track levels are the one exception: they are on the
  command line and still applied live, as above. Saving tells you which
  happened. [→ HOT-RELOAD.md](docs/HOT-RELOAD.md)
- **Retained MQTT telemetry** with Home Assistant discovery, so the stream shows
  up as entities in a dashboard you already run. [→ MQTT.md](docs/MQTT.md)
- **TLS that configures itself** — Let's Encrypt when the box has a public name,
  a local CA when it does not, and out of the way when a proxy already
  terminates it. [→ TLS.md](docs/TLS.md)
- **Single static binary.** UI embedded, pure-Go SQLite, no cgo, no runtime
  dependency except FFmpeg itself.

</details>

## How it compares

| | polyemesis | datarhei/Restreamer | restream.io |
|---|---|---|---|
| Per-destination audio mix | **Yes** — the point of it | No | No |
| Video re-encoded per destination | No (`-c:v copy`) | Optional | Yes, server-side |
| Self-hosted | Yes | Yes | No |
| Cost | Your hardware | Your hardware | Subscription |
| Maturity | Pre-release | Established | Commercial product |

If every platform can take the same mix, Restreamer is an established choice.
polyemesis is for when each platform needs its own.

More detail in [docs/COMPARISON.md](docs/COMPARISON.md).

## Requirements

**FFmpeg 8.0 or later, with libsrt.** Two separate things, and they fail
differently: polyemesis **refuses to start** on FFmpeg older than 8.0, and
starts-with-a-warning on a build that has no SRT — leaving you RTMP, which is
one stereo pair and therefore nothing to route.

```bash
ffmpeg -version | head -1
ffmpeg -protocols | tr ' ' '\n' | grep -x srt      # must print: srt
```

Use the exact match. `grep srt` also matches `srtp`, a different protocol that
every build lists, so the loose check passes everywhere and tells you nothing.

Ubuntu 26.04 packages FFmpeg 8.0. Several other current server distributions
ship one that is too old — Ubuntu 24.04 (6.1.1), Debian 13 (7.1.5) and older all
fail the floor — so `apt install ffmpeg` is not a universal answer, and
Homebrew's macOS build has no SRT at all. The installer fetches a pinned static
FFmpeg 8 build for you (`--ffmpeg force`), and the Docker image bundles one.
[docs/INSTALL.md](docs/INSTALL.md#the-ffmpeg-requirement) has the
per-distribution table and the ways out.

## How it works

- One supervised FFmpeg process listens for the incoming stream and republishes
  it, untouched, as MPEG-TS to an in-process Go **relay hub** on loopback UDP.
- The hub replicates every datagram to each subscriber, so destinations, the
  recorder, the HLS preview and the metering sidecar each read the full stream
  independently and can restart without disturbing the ingest.
- A rendition is that same shape one level up: a supervised FFmpeg reading the
  ingest hub, encoding video only, publishing to a **hub of its own** that its
  destinations subscribe to instead.
- Each destination is its own supervised FFmpeg process: video copied — from the
  ingest hub, or from its rendition's — audio compiled from its routing profile.
- Every child runs in its own process group and dies with the parent.

[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) has the process graph, the relay
design, and the tradeoffs behind each of those choices.

## Good to know before you start

Read this before you invest an evening. These are design decisions, not a
roadmap.

| | |
|---|---|
| **RTMP multitrack is not the operated path.** | Classic RTMP carries one stereo pair. Enhanced RTMP (OBS 30.2+) carries more and works on every supported FFmpeg (8.0 or later) — verified end to end — but is not yet confirmed with OBS publishing. SRT is what is operated. See `docs/evidence/enhanced-rtmp-multitrack.md`. |
| **No per-source ports.** | Every push source is addressed by its token on one SRT port, or its stream key on one RTMP port. Giving one programme its own port for firewall, NIC or QoS purposes is not something polyemesis does. [Why](docs/DESIGN-ONE-PORT-ONLY.md#what-it-costs) |
| **One user, no roles.** | No multi-user model, no per-destination permissions. Access to the UI is full control of the server's streaming — and, through file destinations and expert mode, meaningful control of the machine. |
| **Your source video is your problem.** | Renditions can re-encode down, but polyemesis will not rescue a 4K60 ingest on a box that cannot software-encode it in realtime. |

### Project status

**Pre-release.** Tagged releases exist from v0.1.0, and the API and config
format may still change between minor versions. The test suites are extensive and
green, and the software has been run in earnest — but there are no
production installs beyond that, and no compatibility promises yet. The
[changelog](CHANGELOG.md) records what a first release will contain.

### Platform maturity

Linux and Docker are the primary targets. macOS is a good workstation, and
Windows passes the shared tests but is not yet used in production.

<details>
<summary><b>What is tested on each platform</b></summary>

Four targets, not four equal targets — but they are equal in one specific way
that is worth separating out, because "tested" and "trusted" are different
claims.

**Every platform below clears the same CI floor on every push:** build, vet, the
full Go test suite with FFmpeg present, the binary started and serving, and a
three-track broadcast pushed through it with per-band energy measured in each
destination's output. On that axis Linux, macOS and Windows are identical.

What differs is everything after that:

| Platform | Beyond the shared CI floor | Operationally |
|---|---|---|
| **Linux (server)** | The race detector, 13 acceptance suites, and 3 container suites — none of which run anywhere else | **Primary.** Developed against, deployed, exercised |
| **Docker** | The 3 container suites run against this exact image | **Primary.** Built from this repo, FFmpeg pinned and bundled |
| **macOS** | Nothing further | **Daily driver.** A good workstation and test rig, not a deployment target. Homebrew's FFmpeg has no SRT — [see INSTALL.md](docs/INSTALL.md#ffmpeg-on-macos-the-version-is-fine-srt-is-not) |
| **Windows** | Nothing further | **Unproven.** Nobody runs it in earnest. The service wrapper and installer scripts have never been exercised on a live host, and recording truncation on service stop is a known unresolved defect |

So: Windows is no longer *untested* — the broadcast path demonstrably works
there, and that job has caught real Windows-only bugs. It is *unoperated*, which
is a different and smaller claim than it used to be.

</details>

## Documentation

[`docs/`](docs/) has a full [index](docs/README.md). The ones people reach for
most:

| | |
|---|---|
| [Quickstart](docs/QUICKSTART.md) | Install, add a source and a destination, then stream |
| [Install](docs/INSTALL.md) | Per-platform, including a too-old FFmpeg |
| [OBS setup](docs/OBS.md) | Multitrack over SRT, step by step |
| [Stream Deck](docs/STREAM-DECK.md) | The plugin: install, pairing, each key |
| [Audio routing](docs/AUDIO-ROUTING.md) | The mix matrix, clip protection, loudness |
| [Renditions](docs/RENDITIONS.md) | Shared video encodes and hardware encoders |
| [Connecting platforms](docs/CONNECTING-PLATFORMS.md) | From an installed server to streaming and chat on X, Twitch, Kick, YouTube and Facebook |
| [Platforms](docs/PLATFORMS.md) | What each platform's API allows, and OAuth setup |
| [TLS](docs/TLS.md) | Certificates, reverse proxies, and the SSH tunnel |
| [Configuration](docs/CONFIGURATION.md) | `config.yaml` vs the UI, and which is which |
| [API](docs/API.md) | Every route, with authentication and a worked example |
| [Monitoring](docs/MONITORING.md) | Prometheus metrics and alerts |
| [MQTT](docs/MQTT.md) | Retained telemetry and Home Assistant discovery |
| [Troubleshooting](docs/TROUBLESHOOTING.md) | Organised by what you observe |
| [FAQ](docs/FAQ.md) | The questions that come up first |

## Security

polyemesis has no multi-user model and no per-destination permissions. Treat
access to the UI as full control of the server's streaming.

**Do not expose it to the internet — or to a LAN you do not control — without
TLS.** `tls.mode: auto` is the one-line fix; binding to `127.0.0.1` and using an
SSH tunnel is the zero-configuration alternative. Both are in
[docs/TLS.md](docs/TLS.md), along with the SRT passphrase and RTMPS notes for the
parts of the product that are not the web UI.

[SECURITY.md](SECURITY.md) states the threat model plainly, including what
polyemesis deliberately does *not* defend, and is where to report a
vulnerability — privately, not in a public issue.

## Contributing

**Tried it?** Tell us what your setup looks like and what was awkward in
[Discussions](https://github.com/rainmanjam/polyemesis/discussions). Found a bug?
[Open an issue](https://github.com/rainmanjam/polyemesis/issues). If polyemesis is
useful to you, a star helps other streamers find it.

Pull requests are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) covers setup, the
conventions, and — importantly — the handful of constraints that are not
negotiable, so you find out before writing rather than after.

```bash
make check        # go vet + go test + the UI typecheck
make dev          # backend only, on :8080
make ui-dev       # Vite dev server on :5173, proxying to :8080
make help         # all targets
```

See also [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) and
[CHANGELOG.md](CHANGELOG.md).

## Licence

MIT. See [LICENSE](LICENSE).
