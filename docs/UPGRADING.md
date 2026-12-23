# Upgrading

## The short version

polyemesis migrates its own database on startup. In the normal case, upgrading
is: stop, replace the binary or pull the image (rebuild it, from a clone), start.

**Back up `<dataDir>` first, and check that the backup contains `secret.key`.**
Migrations run forward only — there is no downgrade path, and a backup is the
only way back. **From 0.7.0 onward a backup without that one file is not a
backup**, because the stream keys in the database are sealed with it and nothing
else can open them. 0.7.0 was released on 2026-08-28 and every release since
carries the same rule, so this applies to you now; see
[Upgrading to 0.7.0](#upgrading-to-070-sealed-stream-keys--breaking-to-roll-back)
before you start, including its **mandatory** remediation if you have already
upgraded.

**`install.sh` writes a guarded `update.sh` that does most of this for you** —
it stops the service, takes the backup, refuses to proceed if the copy is
missing `secret.key` or does not open, and then:

- **docker mode:** pulls the new image and brings the container back up. That
  is the whole upgrade.
- **binary mode:** fetch the release asset first
  (`polyemesis-<tag>-linux-<arch>`) and pass it with its tag:

  ```sh
  sudo /opt/polyemesis/update.sh --binary ./polyemesis-v0.10.0-linux-amd64 --version v0.10.0
  ```

  Before stopping anything it refuses a file whose sha256 is not the one the
  release's `SHA256SUMS` publishes for this host's architecture, one that will
  not run here, and one whose `-version` is not the tag. It then takes the
  backup, installs the file, starts the service and checks it stayed up; if it
  did not, it names `rollback.sh`. `--sums FILE` checks against a local
  `SHA256SUMS` on a host without GitHub access. Without `--binary`, it stops
  after the backup **with the service still stopped** and prints the two
  commands that finish it by hand.

In binary mode `update.sh` also checks the caption fonts before it stops
anything, and installs any that are missing (fontconfig, DejaVu and, unless you
installed with `--no-cjk-fonts` or pass it to `update.sh`, Noto CJK) — see
[Caption fonts](INSTALL.md#caption-fonts). When they are present it runs no
package manager, and a font that will not install is a warning, never a reason
to refuse the upgrade. An `update.sh` written before this change does not do
it; re-run `install.sh` to regenerate it.

If you installed with `install.sh`, run `sudo <installDir>/update.sh` rather
than the manual steps below — including for a binary you copied in by hand
afterwards. Operators who installed before 0.7.0 do not have it: re-run
`install.sh` to regenerate it, or follow the manual procedure.

> This page had said 0.7.0 was *"not yet released"* here while saying seventy
> lines further down that it was tagged and that its remediation was mandatory.
> An operator who read only the summary above concluded the `secret.key`
> requirement was not theirs yet. Corrected 2026-09-03; the version-specific
> notes below have been the authority throughout.

**The manual procedure, binary install.** The same guards `update.sh` applies,
in a form you can paste: it runs in its own shell, so a refusal stops the
procedure without closing your terminal, and nothing after a failed check runs.
Put the name of the binary you downloaded on the first line; the paths inside
are the defaults `install.sh` and the shipped unit use.

```sh
sudo sh -eu -s -- "$PWD/polyemesis-v0.10.0-linux-amd64" <<'EOF'
NEW="$1"                               # the binary you downloaded, as an absolute path
DATA=/var/lib/polyemesis
BIN=/usr/local/bin/polyemesis
test -f "$NEW" || { echo "no file at $NEW" >&2; exit 1; }
chmod 0755 "$NEW"                      # a curl -fLO or browser download arrives 0644
dest="$DATA.bak-$(date +%F-%H%M)"      # minutes, so a second upgrade today gets its own copy
if [ -e "$dest" ]; then                # cp -a would nest the copy INSIDE the old one
  echo "refusing: $dest already exists" >&2; exit 1
fi
systemctl stop polyemesis              # a live WAL database does not copy consistently
cp -a "$DATA" "$dest"
cp -a "$BIN" "$dest/polyemesis.previous"   # the way back, kept beside the data
if [ ! -f "$dest/secret.key" ]; then
  echo "refusing: $dest has no secret.key. Service is stopped: systemctl start polyemesis" >&2
  exit 1
fi
V="$BIN"                               # the installed version checks the copy...
if ! "$BIN" -help 2>&1 | grep -q -- -verify-backup; then
  V="$NEW"                             # ...unless it predates 0.9.0, which has no -verify-backup
  echo "installed binary predates -verify-backup (0.9.0); checking the copy with $NEW"
fi
if ! "$V" -verify-backup "$dest"; then
  echo "refusing: $dest does not verify. Service is stopped: systemctl start polyemesis" >&2
  exit 1
fi
install -m 0755 "$NEW" "$BIN"
systemctl start polyemesis
echo "upgraded; backup and previous binary in $dest"
EOF
```

`-verify-backup` runs before the binary is replaced, deliberately: if the check
fails you still have a working binary and an intact data directory. It uses the
installed binary when that has the flag, and the new one when it does not:
`-verify-backup` first shipped in 0.9.0, so an 0.8.x or older install would
otherwise stop on `flag provided but not defined` and report a good backup as
bad. Checking with the newer binary is sound because the check never migrates
and never reads the schema version; it opens the copy read-only, runs SQLite's
`integrity_check`, and looks for polyemesis's tables, which every release has.

To go back afterwards, restore the **state** from the backup and leave the
media alone. The data directory also holds `recordings/`, `uploads/`, `hls/`,
`playout/`, `models/`, `fonts/` and `logs/`; deleting it and copying the backup
over it would lose everything written there since the upgrade. The restored
database does not list those newer files, but they stay on disk.

```sh
sudo sh -eu -s -- /var/lib/polyemesis.bak-<stamp> <<'EOF'
BAK="${1%/}"
DATA=/var/lib/polyemesis
for f in polyemesis.db secret.key polyemesis.previous; do
  test -f "$BAK/$f" || { echo "refusing: $BAK has no $f" >&2; exit 1; }
done
systemctl stop polyemesis
# the newer database's log must not be replayed into the older file
rm -f "$DATA/polyemesis.db-wal" "$DATA/polyemesis.db-shm"
for src in "$BAK"/* "$BAK"/.[!.]*; do
  [ -e "$src" ] || continue
  name="${src##*/}"
  case "$name" in
    polyemesis.previous|recordings|uploads|hls|playout|models|fonts|logs) continue ;;
  esac
  rm -rf "${DATA:?}/$name"             # polyemesis.db, secret.key, tls/ and other state
  cp -a "$src" "$DATA/$name"
done
install -m 0755 "$BAK/polyemesis.previous" /usr/local/bin/polyemesis
systemctl start polyemesis
echo "rolled back to $BAK; media directories kept as they were"
EOF
```

Always restore `secret.key` with the database; see
[Rolling back](#rolling-back).

**The manual procedure, Docker.** Two shapes, and they upgrade differently:

- **`install.sh --mode docker`** runs a published image, so the new version
  arrives with `docker compose pull`. Use its `update.sh`.
- **`docker compose` from a clone of this repository** *builds* its image — the
  service has `build:`, not `image:` — so `docker compose pull` fetches nothing
  and `up -d` restarts the version you already had, with no error. The new
  version arrives with `git pull`, and reaches the container only with
  `up -d --build`.

  Such a build reports its version as `compose`, so the in-app update check
  says the versions cannot be compared and `GET /upgrade/plan` tells it to
  rebuild rather than pull. For an update check that can compare versions,
  switch the service to `image: rainmanjam/polyemesis:<version>` -- image tags
  have no leading `v` (`0.10.0`, not `v0.10.0`).

For the clone, from its directory:

```sh
sh -eu <<'EOF'
backups="$HOME/polyemesis-backups"     # OUTSIDE the clone -- see below
vol=polyemesis-data                    # check with `docker volume ls` -- see the warning below
docker volume inspect "$vol" >/dev/null
mkdir -p "$backups"
archive="$backups/polyemesis-$(date +%F-%H%M).tar.gz"
[ ! -e "$archive" ] || { echo "refusing: $archive already exists" >&2; exit 1; }
docker compose down                    # stopped, so the database is not copied mid-write
docker run --rm -v "$vol:/data:ro" -v "$backups:/backup" alpine \
  tar czf "/backup/${archive##*/}" -C /data .
tar tzf "$archive" | grep -qx './secret.key' || {
  echo "refusing: $archive has no secret.key. Bring it back with: docker compose up -d" >&2
  exit 1; }
git pull --ff-only
docker compose up -d --build
echo "upgraded; backup at $archive"
EOF
```

**Keep the archive out of the clone.** The image build is `COPY . .` from the
clone, and `.dockerignore` does not know about backup tarballs — an archive
written into the working directory (as this page used to say, with
`-v "$PWD:/backup"`) is copied into the build stage on the next `--build`,
`secret.key` and all.

The paste-safe `sh -eu <<'EOF'` form matters here too: the old snippet's
`docker volume inspect … || exit 1` closed the terminal it was pasted into when
the volume was missing — the moment you most need that terminal.

> **Check the volume name before you trust the backup.** `docker run -v` creates
> a missing volume instead of failing, so backing up a name that does not exist
> exits 0 and writes an empty archive — and the upgrade that follows cannot be
> undone. Compose prefixes volumes with the project name unless the volume pins
> its own; installs made before that pin was added carry
> `polyemesis_polyemesis-data` rather than `polyemesis-data`. Run
> `docker volume ls` and use the name you actually see. To adopt the pinned name
> permanently, copy the old volume across once:
>
> ```sh
> docker volume create polyemesis-data
> docker run --rm -v polyemesis_polyemesis-data:/from -v polyemesis-data:/to \
>   alpine sh -c 'cp -a /from/. /to/'
> ```

Watch the first minute of the log. Migrations report what they did; a failure
there is much easier to deal with before you start streaming on it.

## Before you upgrade

- **Read the [CHANGELOG](../CHANGELOG.md).**
- **Stop cleanly.** Recordings are finalised during shutdown, which can take
  up to 35 seconds. Killing the process truncates whatever was being written.
  The compose files set `stop_grace_period: 45s` and the systemd unit sets
  `TimeoutStopSec=45`. Do not lower either. A compose file written before the
  release after 0.10.0 says `30s`: raise it to `45s`.
- **Check the FFmpeg floor.** It is 8.0 today (it was 6.0 up to and including
  0.11.0 — see below). If a release raises it, the server refuses to start
  rather than failing later in a confusing way, and the refusal says how to get
  past it.

## What migrations do

They run automatically and forward only. Two properties they hold to:

- **A migration that reads does not write.** This sounds obvious; it was
  violated once, when a migration called a settings getter that *seeded* a
  settings row as a side effect. That is why the migration path now uses a
  read-only accessor.
- **New columns are added with a safe default**, so an older database keeps
  working without intervention.

There is **no downgrade**. An older binary against a newer database is
unsupported and may fail in ways that are not obvious. Restore the backup
instead.

One case is known to be benign, and is written down so nobody has to guess: a
setting added to a programme's stored `ingest` block, such as
`ingest.autoStop` (stop on ingest loss), needs no migration (the schema version
stays 1). An older binary reads the stored row with a lenient decoder and ignores
the key, so a rollback still starts. Its next save of that programme rewrites the
row without the key, which leaves the feature off after you move forward again;
switch it back on. The older binary's API rejects a request that sends the key
(`400`, unknown field), so a script that does must not run against it.

## Version-specific notes

> **Everything in this section is released and applies to you.** Read every
> note between the version you run and the one you are moving to, newest
> first. The newest heading in [CHANGELOG.md](../CHANGELOG.md) is the authority
> on what a tag contains, and `.github/workflows/release.yml`'s changelog-gate
> refuses to let a tag publish unless that heading agrees with it; every
> released version has a note here, even when the note is "nothing to do". If
> you are coming from 0.6.0 or earlier, the 0.7.0 note below — including its
> **mandatory** remediation — is work you still have to do.

### Upgrading to 0.19.0

**Nothing to do on most hosts.** No default and no setting changes. The schema
version stays 1, so a 0.18.4 binary opens a 0.19.0 database and going back needs
no restore.

**If you use the Stream Deck plugin, update both.** Update the Stream Deck app to
7.6 or later first (it was 7.1), then install the plugin attached to this
release and run this server version with it. On an older server, a stop
pressed while **Go live** is still starting destinations is undone for the ones
it had not reached.

**API clients that call `POST /destinations/start-all`:** a destination stopped
while the request is running now comes back as `skipped` instead of `started`.

**If several proxies each add their own `X-Forwarded-For` line,** sign-in limits
and the audit log now read all of them, so the recorded client address can
change. Check that every proxy of yours is in
`trustedProxies`.

### Upgrading to 0.18.4

**Nothing to do on most hosts.** No default and no setting changes. The schema
version stays 1, so a 0.18.3 binary opens a 0.18.4 database and going back needs
no restore. Both run on FFmpeg 8.x, 9.0 and 9.1.

**If a destination's expert input arguments still include `-thread_queue_size`**
(the 0.18.2 note asked you to remove it), 0.18.4 now does it for you at start:
the option is left out, the rest of the input arguments still apply, and the
log and the expert editor say what was left out. Saving it in the input
arguments is refused; on the output side it is still accepted. Rolling back to
0.18.3 on FFmpeg 9.1 brings back the old failure for such a destination.

**Docker images:** the default image ships FFmpeg 8.1.4 (was 8.1.3), because
Alpine 3.24 no longer serves 8.1.3. The CUDA image moves to BtbN's 2026-11-30
build of the 8.1 branch (`n8.1.3-1018`, was `n8.1.3-9`). The VA-API image is
unchanged.

### Upgrading to 0.18.3

**Nothing to do.** No default and no setting changes. The schema version stays
1, so a 0.18.2 binary opens a 0.18.3 database and going back needs no restore.
Both run on FFmpeg 8.x, 9.0 and 9.1.

### Upgrading to 0.18.2

**Nothing to do on most hosts.** No default and no setting changes. The schema
version stays 1, so a 0.18.1 binary opens a 0.18.2 database and going back needs
no restore.

**Moving to FFmpeg 9.1? Upgrade polyemesis first.** On FFmpeg 9.1, 0.18.1 and
earlier start none of their outputs: every destination, recording, rendition,
meter and playout exits at once with "cannot be applied to input url". 0.18.2
runs on 8.x, 9.0 and 9.1 alike. The same applies to a rollback: going back to
0.18.1 on a host that has 9.1 takes everything off air. Homebrew already ships
9.1. The Docker images are not affected: they ship 8.1 (8.0 in the VA-API image).

**Check one thing if you use expert arguments.** If a destination's expert
input arguments include `-thread_queue_size`, remove it before moving to FFmpeg
9.1; that destination will not start otherwise. The console's example in that
field used to suggest it. On the output side it is still accepted.

**Only for a WebSocket client you wrote yourself:** a request to `/api/v1/ws`
that says `Connection: upgrade` but has no `Upgrade: websocket` header is now
refused with 426 instead of 400. Browsers and standard WebSocket libraries send
both headers, and a plain GET is still a 400.

### Upgrading to 0.18.1

**Nothing to do on most hosts.** This release fixes four wrong readings in the
console. One of them, free disk space, also decides when recording stops and
when uploads or delay spills are refused; see the next paragraph. No default
and no setting changes.

**Check one thing if recordings, uploads or the delay buffer sit on a Linux
volume whose I/O block size is larger than its allocation unit.** Free space on
such a volume read many times too large, so the free-space floors tripped far
too late, if at all. They now see the true figure: with less free than a floor,
recording stops, and uploads, normalised playlist copies and delay spills are
refused, where 0.18.0 went ahead until the volume really filled. A refused
delay spill drops that segment, so the delayed output loses that stretch. The
`disk.low` alert's absolute floor and the `polyemesis_recording_free_bytes` and
`polyemesis_recording_total_bytes` gauges read the same figure, so on such a
volume they drop by the same ratio and an alert of your own built on them may
fire; the alert's percentage test is unaffected. Look at the Disk card on the
Recordings page after upgrading. Linux volumes where the two block sizes match
(ext4, xfs, btrfs and most others), macOS and Windows read as before.

**New clips get a record file.** Each clip captured from now on is saved with a
small `….ts.meta.json` beside it holding its length, whether it starts on a
keyframe, and its note. Clips captured before the upgrade have none and show
"Start not checked". `GET /clips` and the reply to `POST /clips` gain a
`measured` field. No field is renamed or removed; for a clip with a record,
`seconds`, `keyframeAligned` and `note` now carry the measured values, where
0.18.0 always listed zero, false and empty. The stream report's clip lengths
change the same way.

**No schema change, and a 0.18.0 binary opens a 0.18.1 database.** The schema
version stays 1. If you go back to 0.18.0, it lists clips as before and ignores
the record files, but it leaves a clip's record behind when the clip is deleted
or expires, and with clip offload on it uploads the record files to the bucket
as well (the local files stay). Restoring your backup does not touch the clips
folder, so delete the `.meta.json` files there yourself if stranded records or
bucket copies matter to you. Records stranded this way are not cleaned up by a
later upgrade, and their bucket copies stay until your bucket's lifecycle rule
removes them.

### Upgrading to 0.18.0

**Nothing to do.** No default changes: the new `ingest.autostopped` alert is
raised only on a programme where stop on ingest loss is on, and a rule that
names its `events` hears it only if you add it to the list. The binary and the
Docker images are built with Go 1.27.4, which fixes GO-2026-6859.

**No schema change, and a 0.17.0 binary opens a 0.18.0 database.** The schema
version stays 1. A rule that subscribes to `ingest.autostopped` still loads and
alerts under 0.17.0, but 0.17.0 refuses to save that rule until the event is
taken out of its list, because it does not raise that event. For a clean
rollback, restore the backup you took before upgrading.

### Upgrading to 0.17.0

**Chat send now goes only to platforms that are live.** `POST /api/v1/chat/send`
and the chat composer used to post to every connected chat. By default they now
post only to a chat whose platform has an enabled destination on air linked to
that account (or, for YouTube and X, a live chat or broadcast). The others come
back `skipped` with `reason: "notLive"`, and when nothing is live the request is
refused with `409` (`code: "no_platform_live"`). A script that sends only `text`
and relied on the old fan-out should send `"to": "all"`, or name the platforms
with `"platforms": [...]`. Chat polls follow the same rule. See
[API.md](API.md) and [CONNECTING-PLATFORMS.md](CONNECTING-PLATFORMS.md).

**A YouTube destination linked to a connected account now gets its own
broadcast when it goes live.** It is on by default: polyemesis creates the
broadcast, binds it to the stream that holds your stored key, ends it when you
switch the destination off, and reads chat from it. It never creates a stream or
changes a key, and it leaves a stream that already has a live broadcast alone, so
a destination that was on air when you upgrade is not touched until you switch it
off and on. To keep using YouTube Studio's *Stream now*, turn on **Use YouTube
Studio's Stream now instead** on the destination. See
[PLATFORMS.md](PLATFORMS.md#youtube-go-live-broadcasts).

**A Facebook destination linked to a connected account fetches a fresh live
video every time it starts**, so you no longer press *Refresh key* after a stop.
A pasted key is unchanged.

**Stop on ingest loss is new and off.** Nothing changes until you turn it on for
a programme; it asks for its own confirmation. See
[OBS-BRIDGE.md](OBS-BRIDGE.md#stop-on-ingest-loss-the-fallback). The rollback
note for the setting is in the paragraph on `ingest.autoStop` under
*What migrations do*.

**No schema change, and a 0.16.0 binary opens a 0.17.0 database.** The schema
version stays 1 and nothing in this release adds a table or a column. Settings
0.16.0 does not know — stop on ingest loss and the new YouTube broadcast options
on a destination — are read leniently and ignored by 0.16.0, and dropped the
next time it saves that programme or destination. For a clean rollback, restore
the backup you took before upgrading.

### Upgrading to 0.16.0

**X Livestream is on by default.** `POLYEMESIS_X_LIVESTREAM` unset or empty now
switches the X Livestream family on (stream key, go-live, chat read and send,
moderation); 0.15.0 left it off. If you relied on it being off, set
`POLYEMESIS_X_LIVESTREAM=0` (`false`, `off` and `no` also work) before you
start 0.16.0. Any other value is read as before: `1` or `true` is on, anything
else is off. `POLYEMESIS_X_PUBLISH` and `POLYEMESIS_CAPTIONS_FACEBOOK` stay off
by default.

**Reconnect Twitch and X once.** Twitch's scope version moves from 5 to 6 and
X's from 1 to 2. The console shows a **Reconnect** banner naming what
the reconnect unlocks: for Twitch, moderation tools, Shield Mode, moderators and
VIPs, AutoMod and live alerts; for X, follow and subscription alerts and clip
posting. Connecting X now asks for `tweet.write` and `media.write`, which only
posting clips needs; livestreaming and chat do not. The banner can be dismissed
per account and version; the newer features stay off for that account until you
reconnect.

**Recommended automod protection is offered, and on for a fresh install.** A
fresh install starts with the pack on. An existing install is never switched on
silently: its settings carry no answer (`automod.protection.state` is empty),
nothing new runs, and the console offers the pack with **Turn on** and **Not
now** (Settings, Pipeline, Recommended protection, and a banner above the
Flagged list on the Chat page). With the pack on, a hit for hate and slurs,
doxxing, scams, floods, impersonation of your moderators or a raid is **flagged
in the Flagged list and held off every overlay** (release it with **Show on
overlay**); shouting, emote walls, near-duplicate repeats and contextual hate
terms flag only. **Nothing is sent to a platform until you arm a ladder rung**
(delete, time out or ban, per platform, off by default). A matrix cell for the
pack is refused on save unless the pack is on in the same save. On a fresh
install the Jev model is asked only about the hard cases
(`automod.protection.modelScope` is `hard`); an existing install keeps `all`, as
before. `docs/AUTOMOD.md` has the exact behaviour.

**New Twitch destinations connected through an account default to RTMPS.**
Fetching the stream key hands back `rtmps://live.twitch.tv:443/app` for a
destination with no URL yet, which also passes networks that block port 1935.
A destination that already has a URL keeps its scheme across a key refresh, so
plain RTMP on a network that refuses TLS survives.

**Archive compression is refused.** It never had a setting, so every archive
job failed. `POST /api/v1/library/recordings/{id}/jobs/media.archive` now
answers `400` ("archive compression is not available yet"), and the Jobs page
no longer lists the kind. A job of that kind stored by an earlier version still
lists, as "Archive compression", and fails with a message that says so. A script
that queued archive jobs must stop.

**Platform bitrate warnings follow the platforms' own pages.** Twitch's audio
warning is now at 160 kbps (it was 320), so a destination sending more than that
to Twitch shows the audio-bitrate warning. Kick's 160 kbps audio warning is
gone, and Twitch's 6000 kbps video figure is advice and no longer a ceiling.
`GET /api/v1/services` reflects these.

**Other input that is now refused or counted differently.**

- Saving a destination (`PUT /api/v1/destinations/{id}`) refuses a routing
  profile that would stream silence, as creating one already did. A save that
  changes neither the profile nor the programme is still accepted.
- The default programme is the running source, not the first row, in Settings,
  `/system`, transcripts and the OBS bridge; the first row only when none is
  running.
- With `trustProxyHeaders` on, all four forwarded headers are believed only from
  loopback and `trustedProxies`. A proxy on another host or container, including
  one on the Docker host (`172.17.0.1`), must be listed in `trustedProxies`, or
  the session cookie loses its `Secure` flag and OAuth redirect URIs fall back to
  the internal `http://` address. The startup log says so.

**Rolling back to 0.15.0.** The schema version stays 1. The new objects are
additive and idempotent (`CREATE TABLE IF NOT EXISTS viewer_notes`, and a
nullable `destinations.preset_id` column), and the 0.15.0 binary was checked to
open a 0.16.0 database and load its settings: `db.Open`, `GetSettings` and
`Validate` all succeed on the empty 0.16.0 fixture and on a 0.16.0 database
with protection turned on and saved (with Twitch native-term records),
activity enabled, a viewer note and a destination with a preset. Three things
to know, because 0.15.0 does not understand what 0.16.0 wrote:

- 0.15.0 ignores the `automod.protection` and `activity` settings blocks, and
  the first settings save under 0.15.0 drops them. Rolling forward again, an
  existing install is offered the pack afresh, and the Twitch records of which
  blocked terms polyemesis added are gone (**Remove the terms polyemesis
  added** can then no longer find them; remove those terms in Twitch).
- A chat overlay saved with an `alerts` style block is refused by 0.15.0 (it
  rejects style fields it does not know): that overlay's style fails to parse
  until you remove the block or restore the overlay.
- `viewer_notes` stays in the file and is never read, and `preset_id` is not
  used. Nothing needs cleaning up.

Back up `<dataDir>` first all the same, with `secret.key`: the checks above
cover a clean downgrade, not a database a 0.16.0 run has since changed.

### Upgrading to 0.15.0

**Check your Kick and Twitch destinations before you upgrade.** An Amazon IVS
ingest URL without the `/app` application path (Kick's dashboard prints
`rtmps://<host>.global-contribute.live-video.net/`) never worked: IVS drops the
connection when the stream key arrives as the application name. Under 0.15.0 a
destination saved that way is **held after three quick refusals** and waits for
**Retry**, where 0.14.0 restarted it for ever. Edit its URL to the one the card
names (`rtmps://<host>:443/app`) and press Retry.

- **The REST API refuses to save one.** `POST /api/v1/destinations`, and a
  `PUT /api/v1/destinations/{id}` that changes the URL to one, answer `400` and
  name the URL that works. A script that creates Kick destinations from the
  dashboard's URL as printed must add `/app`. A destination that already holds
  such a URL can still be renamed and saved, with a warning each time.
- **Refresh stream key** stores the corrected URL when a platform answers with
  an IVS URL without `/app`, and its response says so.

**An RTMPS connection that opens and is then dropped is a refused key, on every
platform.** FFmpeg's only TLS-level line in that case is the encrypted socket's
read failing, which 0.14.0 classified as **Secure (TLS) connection failed**
(`tls`) and retried for ever. 0.15.0 classifies it as `key_rejected`, as an
unknown RTMP application is, so three quick ones in a row hold the destination
until **Retry**. `tls` is now kept for a connection that could not be opened and
for a certificate failure. An alert rule or webhook receiver keyed on `tls` will
see `key_rejected` for these failures. For a linked account, a `key_rejected`
verdict also asks the platform whether the key is still one of the account's
keys, as it already did for other refusals. For an IVS URL without `/app`, the
failure reason carries a new `urlFix` field with the corrected URL (in
`/status` and MCP `get_destination`), and alert messages name it in their
text. Automation webhooks carry `cause`, `held` and `keyChanged` as before, not
the corrected URL.

**A destination card shows Starting, not LIVE, until media moves.** The card,
the YouTube vertical row and the Renditions page used to draw any destination
whose FFmpeg was running as on air, even while every connect was refused; the
on-air bar now counts such a destination as coming up. The API's process
`state` is unchanged. The header's live count and the
dashboard lane headings still count it as live.

**Instagram Live is a manual-key destination** instead of a preset marked
unsupported. Paste the stream URL and key from Instagram's desktop flow
(**+ Create → Live video → Go live with streaming software**); a persistent key
keeps the destination ready between live videos. A live video ends after one
hour; end it in Instagram before stopping the destination. Instagram Live needs a public
professional (Creator or Business) account with 1,000+ followers, and the
**Go live** click and ending the live video stay in Instagram. API clients see
the capability matrix move Instagram from unsupported to manual key, and the
limits table gain Instagram's one-hour cap (as reported by Restream; it drives
no countdown, because Instagram destinations save as `custom`).

**Nothing else changes.** The database schema is unchanged (version 1), so a
0.14.0 binary opens a 0.15.0 database. The first start runs no new step.

### Upgrading to 0.14.0

**Check two things before you upgrade: the first start of 0.14.0 acts on both.**

- **Pre-announced events of shows no schedule will air are cancelled.** The
  pre-announce sweep runs at start and on every tick, and it now withdraws the
  upcoming event of each pre-announcement whose schedule was deleted, switched
  off, turned into a stop, or no longer names the destination. On YouTube that
  cancels the event, which cannot be undone; a Facebook event is forgotten and
  named in the log at `WARN` for you to remove on Facebook. A destination that is
  on the air is left alone. If a schedule you switched off under 0.13.0
  pre-announced a show you still mean to air, switch the schedule back on before
  you upgrade.
- **The public playout page answers `503` if the programme it was published
  from no longer exists.** Under 0.13.0, deleting that programme silently showed
  viewers the default programme instead. 0.14.0 refuses to, so such a page goes
  down at the first start. Choose a programme in Playout > Programme for viewers,
  which offers **Use the default programme**.

**A Stream Deck Routing preset key now changes the routing.** Before 0.14.0,
holding it only compiled the preset and showed OK; nothing was saved. With this
release's plugin (`com.polyemesis.streamdeck.streamDeckPlugin` on the release
page) it saves the preset on the destinations of the key's programme: a change
in levels only goes out live, and a destination whose audio graph changes
restarts, on the air as well. A destination that copies its audio is skipped,
and if one destination cannot take the preset, nothing is saved. The plugin from
an earlier release still calls the compile-only route and still changes nothing.

**Signing out ends the account's sessions everywhere**, on every browser and
phone, as a password change does. API tokens, the Stream Deck, the OBS script and
MCP clients keep working.

**Scripts that call the API** see four changed answers:

- `DELETE /api/v1/platforms/credentials/{platform}` answers `409` with
  `code: "creds_in_use"` while accounts still use the app. Send
  `{"confirm": true}` to remove it anyway.
- `DELETE /api/v1/sources/{id}` answers `200` with `{"warnings": [...]}` instead
  of `204` when it has something to report, so treat any `2xx` as success.
  `DELETE /api/v1/destinations/{id}` gains the same `warnings` array.
- `PUT /api/v1/obs` naming a programme that no longer exists answers `400` with
  a sentence instead of a bare `404`.
- The MCP tool `apply_routing_preset` refuses `mix: vod` on a destination that
  has no second mix (it used to create one), and refuses a destination that
  copies its audio.

**Deletes now reach what referred to them, and say what they could not do.**
Deleting a destination or a programme cancels the destinations' upcoming YouTube
events made by a recurring template or a pre-announcement, which cannot be
undone, and deleting, switching off or retargeting a schedule withdraws the
events it pre-announced the same way. Cancelling is best effort: a Facebook
event, a show that has started, a destination on the air, or a platform error
leaves the event in place. Deleting the programme the public playout page is
published from takes the page down, as above. A schedule left with no
destinations is switched off. Deleting a recording removes its stems and
transcript files at once. Read the `warnings` a delete answers with: they name
what is left for you to do, such as an event to remove on Facebook, an
unfinished upload to abort at the storage provider, or a playout rung to
repoint.

**At startup, 0.14.0 tidies leftovers**: an OBS bridge configuration's
references to destinations that no longer exist (such a configuration could not
be saved), recurring-broadcast templates whose schedule is gone, and the planned
rollover settings of deleted destinations. The first recurring sweep also drops
the events of destinations that no longer exist, with one `ERROR` line per event
naming it, for you to remove on the platform. Read the log after the first start.

**Chat follows the platform's developer credentials.** An account whose platform
has no developer credentials stored no longer starts reading chat. If a
platform's chat is missing after the upgrade, add its credentials in Settings →
Platform credentials, then reconnect the account or restart polyemesis: saving
the credentials starts no chat by itself. Rumble, which is keyed by an
environment variable, is unaffected.

**MQTT:** switching MQTT off now deletes the retained state topics it published,
and changing the topic prefix or the instance deletes the old tree or the old
Home Assistant device. A consumer reading those topics sees them go away rather
than go stale. This needs the broker connected at that moment; if it is not, the
log names the tree that was left.

**Schema:** unchanged. 0.14.0 adds no tables and no columns, and the schema
version stamped into the database is still `1`; a fresh 0.14.0 database is
identical to a fresh 0.13.0 one (`internal/db/testdata/release-v0.14.0.db`
against `release-v0.13.0.db`). **A 0.13.0 binary opens a 0.14.0 database.**
Restoring the backup you took is still the rollback this page recommends.

### Upgrading to 0.13.0

**Expert-mode arguments are checked again when a destination starts.** Expert
mode is now session-only: the five expert routes answer `403` to an API token of
any scope, so a script that set expert arguments with a token stops working.
For the signed-in operator, options, filters, `-f` values and encoder-param keys
are allowlists that leave out anything able to touch a file on the server.
Arguments saved before 0.13.0 that fail those rules (for example a `loudnorm` or
`drawtext` filter, or an `-f` that is not a streaming format) are left out of
the command, and the destination starts on its generated command. The expert
editor names what was refused, and the server log says so on every start. If you
relied on expert arguments, open each such destination's expert editor after
upgrading and check what still applies.

**The OBS bridge script sends its token only over HTTPS**, or over plain HTTP
only to the same machine. If your OBS reaches polyemesis on another machine at
an `http://` address, the script now refuses it and sends nothing; point it at
the `https://` address instead.

**`rollback.sh` refuses while this install is on the air**, unless you pass
`--force`. It names the changes it will lose and asks on a terminal before it
starts.

**Schema:** unchanged. 0.13.0 adds no tables and no columns, and the schema
version stamped into the database is still `1`; a fresh 0.13.0 database is
identical to a fresh 0.12.0 one (`internal/db/testdata/release-v0.13.0.db`
against `release-v0.12.0.db`). **A 0.12.0 binary opens a 0.13.0 database.**
Restoring the backup you took is still the rollback this page recommends.

Nothing else to do beyond the short version above.

### Upgrading to 0.12.0

**Native installs: FFmpeg 8.0 or later is now required.** polyemesis refuses to
start on an older FFmpeg and names the binary and version it found. Docker users
are unaffected (the image bundles 8.1). Check this before you upgrade; the fixes
are in [FFmpeg 6.x or 7.x → 8.x](#ffmpeg-6x-or-7x--8x-required).

**Every running destination restarts once.** The command line a destination's
FFmpeg runs has changed in two ways. Each mixed track has a named
`volume@trk<N>` stage, and `-nostdin` is gone from destination processes on
every platform except Windows, because the process now takes live level changes
on its standard input. Every destination's restart signature therefore moves on
the first reconcile after the new binary starts, and each running destination
restarts once: one reconnect per platform. Upgrade when nothing is live, or
accept that reconnect. After that first reconcile, nothing restarts for this
reason again.

**Live gain and mute do not apply on a Windows server.** On Linux and macOS, a
change to a track's gain or mute alone reaches the running destination without
a restart. On Windows the live path is not verified, so every such change still
restarts the destination, as it did before. The API's answer and the
destination's `levelChange` status say which happened.
[HOT-RELOAD.md](HOT-RELOAD.md#live-per-track-gain-and-mute-the-stdin-command-channel)
has the details.

**Schema:** new tables only, plus additive columns. The schema version stamped
into the database is still `1`. 0.12.0 adds tables for the stream timeline
(`timeline_events`), analytics, clip highlights, templates and publications,
chat sanctions and overlays, polls, recurring broadcasts, rollover, captions
ingest, storage offload, OBS and MCP access and the YouTube vertical pairs, and
adds columns with defaults (nullable or `NOT NULL DEFAULT`) to existing tables
such as `destinations`, `sources`, `schedules` and the credential tables. All of
it is created with `CREATE TABLE IF NOT EXISTS` or a guarded `ALTER TABLE ... ADD
COLUMN`. **A 0.11.0 binary opens a 0.12.0 database** and ignores what it does not
know. Things that do not survive reinstalling 0.11.0: a track muted with the new
mute control (0.11.0 does not know `muted`, so the track is heard again) and any
setting held only in a new table or column, such as captions, templates or
scheduled publications. Restoring the backup you took is still the rollback this
page recommends.

Nothing else to do beyond the short version above.

### Upgrading to 0.11.0

**No schema change.** The schema version stamped into the database is still
`1`, and nothing in 0.11.0 adds a table or a column. The one change it makes to
stored data is setting `ingest.mode` to `srt` on sources the console created
with no mode, which 0.10.0 reads like any other SRT source. So a 0.10.0 binary
opens a database 0.11.0 has run against, and reinstalling the old binary is a
working rollback. Restoring the backup you took is still the path this page
recommends, because it is the one you can check.

**Most installs have one thing to do: trust the new local CA**, if TLS mode is
selfsigned. Everything else below applies only if you use the feature it
names. Each item says whether it concerns you in its first line:

- [The self-signed CA is replaced once](#the-self-signed-ca-is-replaced-once)
- [Forwarded client addresses are believed only from trusted proxies](#forwarded-client-addresses-are-believed-only-from-trusted-proxies)
- [First-run setup needs a setup code](#first-run-setup-needs-a-setup-code)
- [Read-scoped tokens no longer read chat](#read-scoped-tokens-no-longer-read-chat)
- [The login throttle counts IPv6 by /64 and has a shared budget](#the-login-throttle-counts-ipv6-by-64-and-has-a-shared-budget)
- [The request log records route patterns](#the-request-log-records-route-patterns)
- [Sources with no ingest mode become SRT](#sources-with-no-ingest-mode-become-srt)
- [API deletes of a source, or of an on-air destination, must be confirmed](#api-deletes-of-a-source-or-of-an-on-air-destination-must-be-confirmed)
- [config.yaml refuses a key it does not know](#configyaml-refuses-a-key-it-does-not-know)
- [The unit `install.sh` writes no longer passes `--addr`](#the-unit-installsh-writes-no-longer-passes---addr)
- [Alert keys name their programme](#alert-keys-name-their-programme)
- [Health reports a programme that is not running](#health-reports-a-programme-that-is-not-running)

#### The self-signed CA is replaced once

> Only installs whose TLS mode resolves to **selfsigned** are affected; acme,
> manual and off are untouched.

**What changed.** The local CA polyemesis generates now carries critical name
constraints: it can sign only for `tls.hostname`, `localhost`, `127.0.0.1`
and `::1`. The CA every earlier release generated has none, so its key —
which sits in `<dataDir>/tls/ca.key` on the server — can sign a certificate
for any website, and every laptop and phone you installed the CA on would
accept it.

**What the upgrade does, automatically, on its first start.** It replaces the
unconstrained CA rather than keeping it. Keeping it and warning was the
alternative, and it was rejected: the risk *is* the old key, and leaving it on
disk for the rest of its ten-year life leaves the risk exactly where it was.
The old `ca.key` is overwritten, a new `ca.crt` and leaf are issued, and the
start logs, once:

```
level=WARN msg="tls: the local CA was replaced; ..." reason="the previous local CA had no name constraints and could vouch for any site" ca=/var/lib/polyemesis/tls/ca.crt caSHA256=...
```

**What you have to do.** Every browser, phone, keychain and Prometheus that
trusted the old CA shows a certificate warning until you:

1. **Remove the old CA** from each trust store. It is the one named
   `polyemesis local CA` with nothing after it; the new one is named
   `polyemesis local CA (<your hostname>)`. Removing it is the half that
   matters for security — an old CA left installed keeps vouching for anything
   its key signs, and that key may still be in a backup.
2. **Install the new one** exactly as the first time, checking its fingerprint
   against the `caSHA256` in that log line — see
   [Trusting the self-signed CA](TLS.md#trusting-the-self-signed-ca).

Also delete `tls/ca.key` from any backup taken before this upgrade, or treat
those backups as holding a key that can impersonate any site to the machines
that still trust the old CA.

**From now on, changing `tls.hostname` also replaces the CA**, with the same
warning, because a CA limited to the old name cannot sign for the new one.
Before, only the leaf was reissued. Set `tls.hostname` explicitly — in a
container especially, where the fallback system hostname is the container ID
and changes on every recreate.

**Rolling back** to a release before this one keeps working: it loads the new
CA as it would any other.

#### Forwarded client addresses are believed only from trusted proxies

**Only if you set `trustProxyHeaders: true`.** `X-Forwarded-For` and
`X-Real-IP` are now read only when the connection comes from loopback or from
an address in the new `trustedProxies` list. Before, they were read from any
peer, so a client that reached the port directly could choose the address the
login throttle and the audit log saw.

**Proxy on the same host (the documented nginx setup): nothing to do.**

**Proxy somewhere else** — nginx on the Docker host in front of the container,
or a load balancer on another machine: add its address or range to
`config.yaml`, or every client behind it shares one throttle key and the audit
log names the proxy:

```yaml
trustedProxies: ["172.17.0.1"]
```

The server logs `ignored X-Forwarded-For from a peer that is not a trusted
proxy` once, naming the peer, when this applies. It also warns at startup when
`trustProxyHeaders` is on and the listener is public, and says whether
`--addr` or `config.yaml` set it.

#### First-run setup needs a setup code

**An install that already has an admin account: nothing to do.** It never
makes a setup code, and signing in is unchanged. On its first boot it deletes
a leftover `<dataDir>/setup-code`, if there is one.

**A fresh install, or a script that provisions one.** `POST /api/v1/setup` now
needs a `setupCode` field. The server writes the code to `<dataDir>/setup-code`
and prints it in its startup banner while no admin exists. Without it, setup
answers `403`. Once an admin exists, it answers `409` (it was `400`). A script
that creates the first admin should do one of these:

- read the code from `<dataDir>/setup-code` (or `docker exec <container> cat
  /data/setup-code`) and send it, or
- set `POLYEMESIS_SETUP_CODE` (12 characters or more) in the server's
  environment and send the same value.

See [INSTALL.md](INSTALL.md#the-first-run-setup-code).

#### Read-scoped tokens no longer read chat

**Only if something reads chat with a `read`-scoped API token.** `GET
/api/v1/chat`, `/chat/messages`, `/chat/search` and `/chat/users` now answer a
read token with `403`, and a read-scoped `/api/v1/ws` socket is no longer sent
`chat` events. It still receives `chatState` (which platforms are connected)
and `chatRetract`, so a monitor that only watches connection state keeps
working. *(Since changed: a read-scoped `/api/v1/ws` socket no longer receives
`chatRetract` either. It names the platform account and the viewer a ban swept,
and `/api/v1/events` already withheld it from read tokens; both now follow the
same table. `chatState` is unchanged.)*

A dashboard, bot or archiver that reads the messages themselves needs an
`admin` token instead: create one under **Settings → API tokens** and replace
the read token in that integration. Nothing else a read token could do has
changed.

#### The login throttle counts IPv6 by /64 and has a shared budget

**Usually nothing to do.** Two things changed in how failed sign-ins (and
first-run setup attempts) are throttled:

- **An IPv6 client is counted by its /64**, not its full address, and an
  IPv4-mapped address (`::ffff:192.0.2.1`) as the IPv4 address. Several
  people signing in from one IPv6 network now share one allowance of five free
  failures before the doubling delay starts — the same as several people
  behind one IPv4 NAT always have.
- **All addresses share one budget**: 100 attempts back to back, then one a
  second. An attempt is charged when it is let through, so requests in flight
  at once cannot overdraw it, and a correct password gives its charge back.

**What you see when the budget runs out.** Sign-in answers `429 too many failed
attempts, try again later` with `Retry-After: 1`, and the server logs
`throttled login` at WARN. The wait is never more than a second per attempt,
but while an address pool keeps guessing at more than one attempt a second, the
budget stays empty and your own sign-in gets intermittent `429`s: retry after a
second and it goes through. If that persists, the guessing is the incident —
block the source at the firewall or reverse proxy; restarting the server resets
the budget but not the attacker.

#### The request log records route patterns

**Only if you parse the server's log.** The `path` field of the `http` request
log line is now the route pattern the request matched, not the URL it arrived
on: `/api/v1/destinations/{id}/start`, not `/api/v1/destinations/7/start`.
That keeps secrets that live in a path, such as the Kick webhook's, out of the
log. A request that matched no route is still logged with its real path, so
404s read as before.

A log query or alert that matched a specific ID in `path` no longer matches;
match the pattern, and correlate with the request's other fields instead.

#### Sources with no ingest mode become SRT

**What changed.** The shared SRT port (6000/udp) now admits a publisher only
into a source whose ingest mode is **SRT**. On 0.10.0 it admitted any source,
so an SRT encoder could publish into an RTMP source (two muxers into one
stream) or a pull source. That is fixed, and RTMP and pull sources now refuse
SRT.

**Who it would have hit.** Every source added from the **Sources** page on
0.10.0 or earlier. The create form sends only a name, so those sources were
stored with **no ingest mode** — and SRT was the only ingest that could ever
reach them, so that is what their encoders were using. Without the migration
below, the first boot after upgrading would refuse those encoders with
`srt publish refused: no SRT pipeline for source`, and nothing on screen would
say why. The `Main` source an install gets from its original single-ingest
configuration normally carries that configuration's mode and is left alone.

**What the upgrade does, automatically, on its first boot.** Every source whose
ingest mode is unset is set to `srt`. Nothing else in the source changes — the
token, latency and passphrase are kept, so the encoder needs no change. The
boot logs which sources it changed, once:

```
level=WARN msg="sources with no ingest mode were set to SRT" sources=[...]
```

The migration only ever finds sources with no mode; a source already set to
SRT, RTMP or pull is not touched, and later boots find nothing to do. There is
no schema change (the schema version stays `1`), so a rollback to 0.10.0 reads
these sources as the ordinary SRT sources they now are.

**New sources.** A source created from its name alone — the Sources page's
**Add source** — is now an SRT source with an SRT publish URL from the start.
The API refuses `"ingest": {"mode": ""}` on create, and refuses clearing the
mode of a source that has one, with `choose an ingest mode: srt, rtmp or pull`.

**What you might need to do.** Only if one of the sources named in that log
line was meant for RTMP or pull: change its **Ingest** on the Sources page.
It could not have been receiving RTMP or pulling while it had no mode, so
nothing that worked before stops working.

#### API deletes of a source, or of an on-air destination, must be confirmed

**What changed.** `DELETE /api/v1/sources/{id}` now refuses (`400`) unless the
request carries `{"confirm": true, "destinations": N}`, with `N` the source's
current `destinations` count from `GET /api/v1/sources`; a count that no longer
matches is `409` and deletes nothing. `DELETE /api/v1/destinations/{id}` now
refuses (`400`) without `{"confirm": true}` when the destination is carrying a
broadcast in `testing` or `live`. The console sends both itself; nothing
changes for someone deleting from the web UI.

**Who it hits.** Scripts and integrations that delete sources over the API
with an admin token — every one of them, because the body is required on every
source delete. Destination deletes are affected only for rows on air; a script
that deletes its own idle or test destinations keeps working unchanged.

**What to do.** Read the source's `destinations` count and send it with the
delete, as in [the API reference](API.md#sources). Add `{"confirm": true}` to a
destination delete that is meant to end its broadcast.

#### config.yaml refuses a key it does not know

**What changed.** A key `config.yaml` does not define — at the top level or
inside `ffmpeg:` and `transcription:`, as `tls:` already did — now stops the
server at startup with the key and its line. Keys are case-sensitive. Until now
such a key was dropped silently and its setting stayed at the default: a
misspelled `trustProxyHeaders` left session cookies without `Secure`, a
misspelled `dataDir` put the database in `./data`. The retired `enhancedRtmp`
key is still accepted and ignored.

Also refused: a `tls.hostname` with no `tls.mode`. That meant `off` — plain
HTTP — while it looked like HTTPS was configured. Write the mode you meant, or
`mode: "off"` if something in front terminates TLS.

**What you might need to do.** Before upgrading, check `config.yaml` against
[CONFIGURATION.md](CONFIGURATION.md). If the new binary refuses to start,
`journalctl -u polyemesis` names the key to fix. Files written by
`install.sh` use only known keys and always write a mode.

The same applies to `--log`. A value other than `debug`, `info`, `warn` or
`error` now stops the server instead of meaning `info`. If your unit or
container command passes `--log warning` or similar, change it to `warn`
before upgrading.

#### The unit `install.sh` writes no longer passes `--addr`

**What changed.** The unit `install.sh` generates used to set the web port
twice. It passed `--addr :<port>` in `ExecStart` and also wrote
`addr: ":<port>"` into `config.yaml`. The flag wins, so editing `addr:` did
nothing. The generated unit now leaves the port to `config.yaml`. An existing
unit keeps its `--addr` until `install.sh` is re-run. The startup warnings now
say when the address came from `--addr`.

**What you might need to do.** Nothing, unless you moved the port by editing
`--addr` in the unit (for example to `:443`). Re-running `install.sh` rewrites
the unit and `config.yaml` with the port you answer, so answer with the port you
use. After that, change the port only in `config.yaml`.

#### Alert keys name their programme

**What changed.** An alert rule's `json` payload gives each alert a `key`.
Three of them now end in the programme's id: `ingest` is now `ingest:<id>`,
`failover` is now `failover:<id>`, and `clipping:track<N>` is now
`clipping:track<N>:<id>`. Their titles now end in the programme's name, and
every stream condition has `sourceId` and `sourceName` fields.
`disk.low` and `disk.recovered` keep the key `disk` and are now sent once per
install, not once per programme.

**What you might need to do.** Only if a script that receives alerts matches
on `key`: match on the prefix (`ingest:`), or on `type`, which has not
changed. Discord and Slack rules need nothing.

**A new event, `alerts.rule_changed`.** Creating, editing or deleting an alert
rule now raises it. A rule with no event boxes ticked receives every type, so
it starts receiving this one too; raise that rule's severity floor to
`critical` if you want only deletions.

#### Health reports a programme that is not running

**What changed.** `GET /api/v1/health` used to answer `"status": "ok"` when
some sources had an engine and some did not, because one running engine was
enough. It now answers `"status": "degraded"` in that state, and the `engine`
check's detail says how many are running, for example
`"1 of 2 source(s) running"`. The HTTP code stays `200`: a restart would not
bring a programme back whose engine could not be built, so this is not a
reason for an orchestrator to kill the process.

**What you might need to do.** Only if an external monitor alerts when
`status` is not `ok`: it now alerts while a programme is down, which is the
intent. Look at the `engine` check's detail to see which count is short, and at
the server log for the `cannot build engine for source` or
`cannot start engine for source` line that names it. A monitor that alerts on
the HTTP code alone is unchanged.

### Upgrading to 0.10.0

**No schema change.** `internal/db` is identical between `v0.9.0` and
`v0.10.0` apart from a test, and the schema version stamped into the database
is still `1`. So a 0.9.0 binary opens a database 0.10.0 has run against, and a
rollback from 0.10.0 to 0.9.0 is the one step on this page where reinstalling
the old binary is enough — though restoring the backup you took is still the
path this page recommends, because it is the one you can check.

Nothing to do beyond the short version above. Read the
[CHANGELOG](../CHANGELOG.md) for what changed in behaviour.

### Upgrading to 0.9.0

Three changes an existing install can notice, none of which touch the data:

- **The default listen address is loopback.** With no `config.yaml` and no
  `--addr`, 0.9.0 binds `127.0.0.1:8080` instead of every interface. The
  shipped systemd unit, the unit `install.sh` writes, every Dockerfile and
  `config.example.yaml` all pass or set an address explicitly and are
  unaffected. A bare binary started with no config, or a `config.yaml` with no
  `addr` key, is now reachable only from the box itself — set `addr` or pass
  `--addr` to widen it. See
  [TLS.md → Binding, and the SSH tunnel](TLS.md#binding-and-the-ssh-tunnel).
- **An explicit `--config` that does not exist refuses to start.** It used to
  boot a second, empty install beside the real one — a new `secret.key`, an
  empty database, and an open `POST /setup` — while looking healthy (#644).
  A unit or launchd job that names a config file must now have one.
- **A container with sources and no running engine fails its `HEALTHCHECK`**
  where it used to pass.

And one that is only good news: **a restored data directory without
`secret.key` is no longer silent.** Boot still mints a fresh key, but it now
logs an `ERROR` naming how many destinations cannot be read, and which.

The generated `update.sh` also changed in 0.9.0 (it stops the service before
copying, verifies the copy with `-verify-backup`, and keeps
`polyemesis.previous`). It is written at install time, so re-run `install.sh`
to get it on an older install.

The schema version stamp is `1` in both 0.8.0 and 0.9.0, so a 0.8.0 binary
does not refuse a database 0.9.0 has opened. That is not the same as the
rollback being safe: 0.9.0 added migrations an 0.8.0 binary knows nothing
about. Restore the backup.

### Upgrading to 0.7.0: sealed stream keys — **breaking to roll back**

0.7.0 encrypts every destination stream key at rest. The key that opens them is
`secret.key`, in `<dataDir>`, and it is generated on first start.

**A restore without `secret.key` looks completely successful and is not.** The
server starts, the database opens, every destination is listed — and each one
comes back **disabled**, because a key that will not decrypt disables its
destination rather than failing open with a wrong key. Nothing is wrong until
you go live, which is the worst moment to find out.

It is easy to get wrong, because `secret.key` is generated when it is absent.
Restore the database without it and the server mints a fresh one — a new key
that cannot open the old rows. Through 0.8.x that happened with no error at
all. From 0.9.0 boot logs an `ERROR` naming the destinations that cannot be
read, but the server still starts and serves, so it is a line in a log, not a
refusal: look for it.

```sh
# Check your backup before you rely on it.
tar tzf backup-<stamp>.tar.gz | grep secret.key
```

**Rolling back to 0.6.0 blanks every stream key.** The sealing migration clears
the plaintext column, and 0.6.0 has no concept of the encrypted one — so the
older binary reads every destination as having an empty key while still marked
enabled. There is no schema version for it to refuse on. Once you have started
0.7.0 against a database, treat the upgrade as one-way and go back via the
backup rather than by reinstalling the old version.

If you already have destinations showing as disabled after a restore, the
`keyUnreadable` field on `GET /api/v1/destinations` says which, and re-entering
the key on each one fixes it.

Also in 0.7.0: **a stream key containing a control character is now refused
when you save it** rather than being silently truncated. A destination carrying
such a key — most often from a terminal paste that appended an escape sequence
— must have its key re-entered before it can be saved again.

#### If you already upgraded to 0.7.0: one-off remediation required

**0.7.0's sealing migration blanked the `stream_key` column but left the
plaintext legible in the database file.** SQLite unlinks the bytes of a
shortened row without zeroing them, and it writes the new rows into the
write-ahead log rather than over the old ones, so both the freed pages of
`polyemesis.db` and the frames of `polyemesis.db-wal` kept readable copies of
every key the migration replaced. `SELECT stream_key FROM destinations` returns
empty; `grep` on the same file returns the key. Measured against a 60-destination
install: 60 plaintext copies still in the raw bytes after a clean-shutdown
upgrade, 122 in the `-wal` after an upgrade over a server that had been killed.

This defeats the one thing sealing at rest is for. A leaked database file was
still a leaked set of live streaming credentials.

**Fixed forward for new upgrades**, which now open the database with
`secure_delete` on and truncate the write-ahead log once the migration has
finished. Since the pre-tag review the checkpoint also runs on a boot that finds
nothing left to seal, which covers the case that was previously permanent: an
upgrade that sealed every row, committed, and then died — power loss, an OOM
kill, a restart landing in the wrong second — used to come back, find no work to
do, return before the checkpoint, and never truncate the log again.

So an install that upgrades now gets its `-wal` cleared on the next start,
whether or not the migration itself was interrupted. What upgrading cannot do is
undo the freed pages: `secure_delete` only governs writes made after it is set,
so **an install that already ran the 0.7.0 migration still needs `VACUUM` once by
hand.** Run the pair, which remains the safe order:

```sh
systemctl stop polyemesis                      # or: docker compose down
sqlite3 /var/lib/polyemesis/polyemesis.db "VACUUM; PRAGMA wal_checkpoint(TRUNCATE);"
systemctl start polyemesis                     # or: docker compose up -d
```

Both statements are still the right thing to run by hand, and neither is
sufficient alone — the newer automatic checkpoint clears the log, not the pages.
`VACUUM` rebuilds
the file without the freed pages but writes the result into the `-wal`, where
the old content stays until it is checkpointed; `wal_checkpoint(TRUNCATE)` on
its own copies the current pages back and empties the log but leaves whatever
was already stranded in freed pages. Run them in that order, in one session,
with the server stopped.

To confirm it worked, check for a key you know:

```sh
grep -c 'live_' /var/lib/polyemesis/polyemesis.db     # expect 0
```

**Every backup taken between upgrading to 0.7.0 and running the scrub still
contains the plaintext**, and so does every backup taken before the upgrade —
the whole point of those is that they predate sealing. The scrub cannot reach
them. Treat those archives as carrying live credentials: if they left the host,
or sit anywhere with a broader audience than the data directory, **rotate the
stream keys** on the platforms rather than trusting the archive. Rotating is the
only remedy for a copy that has already been made.

### Upgrading to multi-source

The existing configuration becomes the **default source**, automatically. All
your destinations, renditions and recordings attach to it. Nothing changes about
how it behaves and no action is required.

Two things worth knowing afterwards:

- Every source gets a **publish token**. The default source's token is minted
  during migration.
- Editing the ingest in **Settings** still works — it writes through to the
  default source. (There was a window where it silently did not; if you are
  coming from a build in that window, check your ingest settings after
  upgrading.)

### Upgrading to one-port ingest

**There is no switch — one port is the only mode.** Every source arrives on the
shared SRT listener (default `6000/udp`) and is told apart by its publish token,
which is the SRT `streamid`; RTMP works the same way, addressed by the stream
key.

An install upgraded from a pre-one-port build keeps its old RTMP stream key
working through a grandfather clause — the Sources page shows it as
`legacyRtmpKey` — but SRT publishers must present the token. Copy the new URL
for each source from the **Sources** page and update your encoders **before**
upgrading, not after.

### Session tokens gained an epoch

A `users.token_epoch` column is added, defaulting to 0, and existing sessions
carry that same value — so nobody is signed out by the upgrade itself. What
changes afterwards is that **changing the password now ends every existing
session**, immediately and everywhere, rather than leaving old cookies valid
until they expire. That is the point of it; it is only surprising once.

### Kick chat webhooks now require signature verification

Kick webhook deliveries are verified against Kick's published RSA key, which the
server fetches from `api.kick.com`. A request that cannot be verified is
refused — including when the key itself could not be retrieved.

If you run Kick chat on a host with restricted outbound access, allow
`https://api.kick.com/public/v1/public-key` before upgrading. Previously an
unverified delivery was accepted; an unauthenticated write path is not something
to fail open on, so it now fails closed instead.

### `failover.playlist.filePath` → `failover.playlist.items` — **breaking**

The playlist is now an ordered list of **stored uploads** rather than one file
path, and `filePath` is gone. This is the only change on this page that can
break an existing automation, so read it before upgrading if you set the
playlist through the API.

What changes:

- **Any payload that still sets `failover.playlist.filePath` is rejected with
  400.** The settings decoder refuses unknown fields, so there is no silent
  no-op — a script that has not been updated fails loudly on its next
  `PUT /api/v1/settings`. Send `failover.playlist.items` instead:
  `{"items": [{"upload": "filler.ts"}]}`.
- An item names an **upload**, not a path. Upload the file through the media
  page (or `POST /api/v1/media`) and use the stored name it returns. A name
  containing a `/`, a `\` or a `..` is refused, and so is a name that does not
  match an upload that actually exists.
- **The old value is migrated for you only when it can be**: at startup, a
  legacy `filePath` that is a bare filename already sitting in the uploads
  directory becomes the single item of the new list. Anything else — a
  `media/loop.mp4`-style path, or a name with no matching upload — is **left
  unmigrated with a WARN in the log**, because `filePath` was resolved relative
  to the data directory and an item is resolved inside `uploads/`, so copying
  the string across would have pointed at a different file. If you see that
  warning, upload the file and re-select it in the playlist.
- **Items must be normalised before a playlist goes on air.** Saving a playlist
  queues one `playlist.normalise` job per distinct upload, which transcodes it
  to the single profile every item has to share. The playlist is unavailable —
  and the slate stays on air — until every item's job has finished. Like all
  background work it yields to a live stream, so an item added while you are
  broadcasting normalises when the stream ends. Watch it on the Jobs page.
- **Every entry plays**, in the order the list gives them, and the list repeats
  from the top when it reaches the end. The lap boundary is not a clean cut —
  see [SCHEDULED-BROADCAST.md](SCHEDULED-BROADCAST.md) for the measured seam.

### `tls.enabled` → `tls.mode`

The old boolean still works, so an existing config keeps its behaviour:

| Old | Behaves as |
|---|---|
| `enabled: true` with `certFile`/`keyFile` | `mode: manual` |
| `enabled: false`, or no `tls` block | `mode: off` |

An explicit `tls.mode` always wins, so you can migrate without deleting the old
key. New installs starting from `config.example.yaml` get `mode: auto`.

### FFmpeg 6.x or 7.x → 8.x (required)

**Breaking for native installs.** polyemesis now requires FFmpeg 8.0 or later
and refuses to start on anything older, naming the binary and version it found.
Docker users are unaffected: the image bundles 8.1. A binary-mode install that
relies on a distribution's FFmpeg is affected if that FFmpeg is below 8 —
Ubuntu 24.04's apt package is 6.1.1 and Debian 13's is 7.1.5. Any one of these
fixes it, and none needs a configuration change:

- re-run `scripts/install.sh --ffmpeg force`, which installs a pinned, sha256-
  checked static FFmpeg 8.1 to `/usr/local/bin` and points `ffmpeg.binary` at
  it, leaving the distribution's copy untouched;
- install FFmpeg 8 or later yourself (Ubuntu 26.04 ships 8.0; Homebrew ships
  9.x) and, if it is not first on `PATH`, set `ffmpeg.binary` and `ffmpeg.probe`;
- switch to the Docker image.

8.x and 9.x are the supported lines; CI tests the latest release of each.

One thing to know if you are comparing behaviour across versions: `-itsoffset`
does **not** produce a per-stream delay — measured against 8.1.2 it moved audio
and video in lockstep and delivered 0 ms for every requested value. polyemesis
uses the `setts` bitstream filter instead, which shifts video alone and
preserves `-c:v copy`. If you had worked around the delay behaviour externally,
you can stop.

## Rolling back

1. Stop the server.
2. Restore `<dataDir>` from the backup.
3. Put the old binary or image back.
4. Start.

Restoring the data directory is not optional. The database will have been
migrated, and the older binary will not understand it.

**Restore the whole directory, including `secret.key`.** Restoring only
`polyemesis.db` is the mistake this section exists to prevent: from 0.7.0 the
database alone is not enough to publish, and the failure is silent until you go
live. See [Upgrading to 0.7.0](#upgrading-to-070-sealed-stream-keys--breaking-to-roll-back).

**The in-app rollback (`POST /api/v1/upgrade/rollback`) swaps the binary and
nothing else.** It does not restore the database or `secret.key`, so it is
safe only when the binary it puts back reads the data as it now stands. Two
cases are not, and it **refuses** both:

- The database is on a schema the previous binary would not open. That binary
  would refuse to start on it. The staged binary is recorded with the schema
  it opens (`<binary>.previous.schema`), and the rollback is refused once the
  database is newer.
- The rollback point has no such record, because the release that staged it
  predates the record. It may be 0.6.x or older, which opens the same schema
  but cannot read the stream keys 0.7.0 sealed: it would start, then fail every
  publish. Nothing on disk tells it from a 0.7.x binary, so it is refused. This
  happens once, on the first upgrade out of a release without the record.

Either way `GET /api/v1/upgrade/plan` reports `rollbackAvailable: false` with
the reason in `rollbackBlocked`, and the endpoint answers `409`. Roll back with
the four steps above. Either way, take and verify a
backup before the first start of a new release: it is the only rollback that
covers the database.

## Verifying an upgrade

Set `POLYEMESIS_URL` to where this install answers. It is not `localhost:8080`
for most installs: `install.sh` defaults to self-signed TLS on 443 in both
modes. The table in
[INSTALL.md → Verifying the install](INSTALL.md#verifying-the-install) lists
each install shape; in short, `https://localhost` for an `install.sh` install
that took the defaults, and `http://localhost:8080` for `docker compose` from a
clone.

```sh
export POLYEMESIS_URL=https://localhost      # see above
polyemesis -version
curl -fsSk "${POLYEMESIS_URL:?set it first}/api/v1/health"
```

**Check no destination came back disabled.** From 0.7.0 this is the first thing
to look at after an upgrade or a restore, because it is the one failure that
looks like success:

```sh
curl -fsSk -H "Authorization: Bearer $TOKEN" "${POLYEMESIS_URL:?set it first}/api/v1/destinations" \
  | jq '[.[] | select(.destination.keyUnreadable) | .destination.name]'
```

`$TOKEN` is an API token from **Settings → API tokens** (see
[API.md](API.md)); a `read` token is enough.

**`[]` is the all-clear, and it is the only one.** A list of names is the
destinations that could not decrypt their stream key — almost always a restore
that omitted `secret.key`. Re-enter the key on each, or restore the file and
restart. **No output at all means the request failed**, and `curl` has said why
on the line above: the wrong address, a certificate it would not accept, or a
`401` for a missing token.

This used to be `curl -s localhost:8080/… | grep -o keyUnreadable | wc -l`, and
that form is worth recognising if you have it in a runbook. On an install
serving HTTPS on 443 the request fails, `-s` hides the failure, and `wc -l`
prints `0` — the all-clear, for the one failure this check exists to find. The
exploratory test that caught it restored a data directory without `secret.key`
and watched the old command report zero.

Then, in the UI: the ingest goes live, each destination reports running, and the
**Meters** page shows loudness after routing. That last one is the real check —
it is measured from what the platforms actually receive, so if it looks right,
the path is right.

If you keep recordings, confirm a new segment appears and plays.
