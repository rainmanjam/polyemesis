# Installing polyemesis

One binary, one dependency. The binary is self-contained — the React UI is
embedded, SQLite is pure Go, there is no cgo and no runtime library to install.
The dependency is **FFmpeg 8.0 or later**, and it is where essentially every
installation problem comes from. Read the FFmpeg part of your platform's
section even if you skip the rest.

- [The scripted install](#the-scripted-install)
- ["I do not have a certificate"](#i-do-not-have-a-certificate--two-different-certificates)
- [Platform maturity](#platform-maturity)
- [The FFmpeg requirement](#the-ffmpeg-requirement)
- [Docker](#docker)
- [Linux (bare metal or VM)](#linux-bare-metal-or-vm)
- [macOS](#macos)
- [Windows](#windows)
- [Verifying the install](#verifying-the-install)
- [Ports](#ports)

---

## The scripted install

On Linux, `scripts/install.sh` does everything on this page interactively —
asks how you want it installed, checks the things that actually go wrong, and
rolls back cleanly if a step fails:

```bash
curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSLO \
  https://raw.githubusercontent.com/rainmanjam/polyemesis/main/scripts/install.sh
less install.sh          # it runs as root; read it first
sudo bash install.sh
```

It offers two modes. **Docker** bundles a known-good FFmpeg with libsrt, so
nothing on the host matters. **Binary** installs the static binary plus a
systemd unit, and will not proceed against an FFmpeg below 8.0 — naming your
distribution's actual version when it recognises it — rather than installing a
service that cannot start. It offers to install a current FFmpeg for you at
that point; declining is what stops the install, not the old version itself.

### What it does, in order

Everything before `confirm_plan` only *reads* the host. Nothing is written
until you have seen the plan and agreed to it, and a failure after that point
runs the rollback trap rather than leaving a half-install behind.

```mermaid
flowchart TD
    start(["sudo bash install.sh"]) --> root{"running as root?"}
    root -- no --> stopRoot["refuses"]
    root -- yes --> os["detect_os"]
    os --> linux{"/etc/os-release?"}
    linux -- no --> stopOS["exits — this installer targets Linux"]
    linux -- yes --> checkonly{"--check given?"}

    checkonly -- yes --> pre["preflight only:<br/>FFmpeg floor + systemd<br/><b>installs nothing</b>"]
    pre --> exitCheck(["exit 0 / exit 1"])

    checkonly -- no --> gather["gather_configuration<br/>mode · ports · TLS"]
    gather --> plan["confirm_plan<br/><i>last point before anything is written</i>"]
    plan --> sysd{"systemd present?"}
    sysd -- no --> stopSysd["dies"]
    sysd -- yes --> mode{"which mode?"}

    mode -- docker --> d1["install_docker"]
    d1 --> d2["install_docker_mode<br/>image carries FFmpeg + libsrt"]
    d2 --> d3["write_helper_scripts"]
    d3 --> fw

    mode -- binary --> b1["install_binary_mode"]
    b1 --> b2["check_ffmpeg<br/><i>see the gate below</i>"]
    b2 --> bf["install_caption_fonts<br/>fontconfig · DejaVu · Noto CJK<br/><i>warns, never fails</i>"]
    bf --> b3["verify SHA256SUMS<br/>then install unit"]
    b3 --> fw

    fw["configure_firewall<br/><b>udp</b>/6000 for SRT"] --> ver["verify"]
    ver --> done(["print_summary"])

    stopRoot:::halt
    stopOS:::halt
    stopSysd:::halt
    classDef halt fill:#4a1d22,stroke:#c0524f,color:#ffdfe0
```

The `--check` branch is what CI runs on every distro in the matrix: it
exercises detection, the architecture gate, the init gate and the FFmpeg floor,
and installs nothing.

### The FFmpeg gate

Only binary mode reaches this; in docker mode the image carries its own FFmpeg
and the host's version is irrelevant.

```mermaid
flowchart TD
    a["check_ffmpeg"] --> onpath{"ffmpeg on PATH?"}
    onpath -- no --> none["states the problem,<br/><b>then offers to install 8.1</b><br/><i>required</i>"]
    onpath -- yes --> parse{"version banner parses?"}
    parse -- no --> unknown["warns and continues —<br/>unknown is not the same as too old"]
    parse -- yes --> major{"major version"}

    major -- "below 8" --> tooold["names your distro's actual version,<br/><b>then offers to install 8.1</b><br/><i>required</i>"]
    major -- "8 or newer" --> fine["clears the 8.0 floor"]

    none --> offer
    tooold --> offer

    offer["offer_ffmpeg_upgrade<br/>static 8.1 build →  /usr/local/bin<br/><b>libsrt verified before anything<br/>is displaced</b>; distro copy untouched"]
    offer --> took{"installed?"}
    took -- yes --> okpath["floor cleared"]
    took -- "no (declined,<br/>skipped, or unattended)" --> stop["<b>install stops here</b>"]

    stop:::halt
    classDef halt fill:#4a1d22,stroke:#c0524f,color:#ffdfe0
```

Two things about that gate are worth stating plainly, because they are the
parts people get caught by:

**Declining ends the install when polyemesis could not start.** With no FFmpeg,
or one below the 8.0 floor, saying no leaves nothing to install against. An
FFmpeg without libsrt is the one exception: polyemesis starts on it with RTMP
only, so after you decline the installer asks whether to continue without SRT.
There is no "works, but older" band any more: with the floor at 8.0, a host
either clears it or does not.

**`--check` never installs anything, including with `--ffmpeg force`.** That
combination reads as two reasonable flags, and a preflight that replaced a
system binary would be a broken promise; it prints what *would* be installed
and exits. `--ffmpeg force` takes the upgrade without asking on a real run,
`--ffmpeg skip` declines it. Unattended runs never install FFmpeg on their own:
with no terminal to ask, the installer refuses and names the flag instead.

Nothing is deleted either way. The static build lands in `/usr/local/bin` ahead
of `/usr/bin` on a default `PATH`, your distribution's package is left where it
is, and the way back is `rm /usr/local/bin/ffmpeg /usr/local/bin/ffprobe`.

**It is always the same build.** The installer downloads one dated BtbN release,
named by `FFMPEG_BTBN_TAG` in `install.sh`, and refuses the file unless its
SHA-256 matches the hash written next to that tag. It does not use BtbN's
rolling `latest` release or the checksum file published beside the download.
So two hosts installed a week apart get the same bytes, and a replaced tarball
is refused before it is extracted or run.

**And `PATH` order does not decide the outcome.** When the installer installs
FFmpeg itself, it writes the absolute path into the config it generates:

```yaml
ffmpeg:
  binary: "/usr/local/bin/ffmpeg"
  probe: "/usr/local/bin/ffprobe"
```

So polyemesis uses the build that was just verified even on a host whose `PATH`
puts `/usr/bin` first. Nothing is pinned when your *own* FFmpeg was accepted —
freezing a path to a distribution package would break your next `apt upgrade`
in a way nobody would connect back to this installer.

### The libsrt check, which is separate from the version

Clearing 8.0 and having SRT are two different questions, and an FFmpeg can pass
the first and fail the second — Homebrew's does, and so do several distribution
builds. That matters more than it sounds: RTMP carries **one stereo pair**, so
per-destination audio routing has nothing to route from, which is the main
reason to run polyemesis at all.

The installer offers the same static build here too, and that build is only
accepted if `ffmpeg -protocols` actually lists `srt`. You can still decline and
continue on RTMP — it works — but it is a choice made against an offer rather
than against a compile-it-yourself instruction.

### It asks the binary, not the version string

A version parsed out of `ffmpeg -version` is prose, and some builds do not
produce a parseable one — a git or nightly build announces itself as
`ffmpeg version N-119534-g...`, with no major number to compare.

Rather than guess, the installer runs a ~50 ms probe that exercises what
polyemesis actually depends on: the modern channel-layout API (the same `pan`
shape the audio router compiles) and `-progress` emitting the fields the engine
reads. A build whose version cannot be parsed but which passes the probe is
accepted on the measurement; one that fails it is refused and offered a
replacement, instead of being assumed fine.

### Caption fonts

Burned-in captions on a vertical short are drawn by FFmpeg's libass: with the
bundled Inter first, then, for any glyph Inter lacks, with the fonts
**installed on the machine**, which libass finds through fontconfig (see
`style.font` in [API.md](API.md)). In binary mode that machine is your host, so
the installer sets those fonts up for you, and captions in Chinese, Japanese,
Korean, Arabic and Hebrew render out of the box:

| Set | Covers | Download |
|---|---|---|
| fontconfig + DejaVu | Latin, Greek, Cyrillic, Arabic, Hebrew | about 3 MB |
| Noto CJK | Chinese, Japanese, Korean | about 60 MB (apt), 75 MB (apk), 85 MB (dnf), 190 MB (pacman) |

The packages, by package manager:

| Package manager | fontconfig + DejaVu | CJK |
|---|---|---|
| apt-get (Debian, Ubuntu) | `fontconfig fonts-dejavu-core` | `fonts-noto-cjk` |
| dnf (Fedora) | `fontconfig dejavu-sans-fonts` | `google-noto-sans-cjk-fonts` |
| dnf (Rocky, Alma, RHEL 9) | `fontconfig dejavu-sans-fonts` | `google-noto-sans-cjk-ttc-fonts` |
| apk (Alpine) | `fontconfig font-dejavu` | `font-noto-cjk` |
| pacman (Arch) | `fontconfig ttf-dejavu` | `noto-fonts-cjk` |

The plan the installer shows before it changes anything has a `caption fonts`
line naming what it will install and the download size. It then runs
`fc-cache -f`, so the service — which cannot write a font cache of its own
under the unit's sandboxing — starts with one already built.

- **`--no-cjk-fonts`** skips the CJK set and still installs fontconfig and
  DejaVu. Chinese, Japanese and Korean captions then show as empty boxes.
- **Already there?** Nothing is installed. Presence is asked of fontconfig,
  and CJK counts as present only when Japanese, Korean **and** Simplified
  Chinese are all covered (`fc-list :lang=ja`, `:lang=ko`, `:lang=zh-cn`). Any
  font that covers them counts, but a Japanese-only font such as IPAGothic
  does not, so Noto CJK still installs next to it.
- **It never stops the install.** polyemesis streams without a single font;
  only captions need them. A package that will not install is a warning that
  names it, and the summary's `Captions` line says what is missing. On Arch the
  installer runs `pacman -S`, never `-Sy`; if the package database is stale,
  run `pacman -Syu` and re-run.
- **Alpine:** `font-noto-cjk` is in the `community` repository, which
  `setup-alpine` can leave disabled. If it is, fontconfig and DejaVu (in
  `main`) still install. For CJK the installer warns with the fix: uncomment
  the `/v<version>/community` line in `/etc/apk/repositories`, run
  `apk update`, then re-run.
- **`--check`** reports the line and installs nothing. It reads the package
  database (`dpkg-query`, `rpm -q`, `apk info -e`, `pacman -Q`) rather than
  running `fc-list`, because `fc-list` can write a font cache and `--check`
  changes nothing.
- **Upgrades keep them.** The generated `update.sh` checks again before it
  stops the service and installs whatever has gone missing, respecting the
  choice you installed with; `update.sh --no-cjk-fonts` declines CJK for that
  run. When the fonts are present it runs no package manager at all.
- **Docker mode** installs nothing on the host: the container draws captions
  with the image's own fonts. Every image ships fontconfig and DejaVu; CJK is
  opt-in at build time — `docker build --build-arg CAPTION_FONTS="fontconfig
  font-dejavu font-noto-cjk" .` for the main image (88 MiB more), or add
  `fonts-noto-cjk` to the package list in `Dockerfile.cuda` /
  `Dockerfile.vaapi`. In any mode, a `.ttf`/`.otf` with the glyphs dropped
  into `<data>/fonts` also works.

The installer is Linux-only, so none of this applies on macOS, where the
system fonts already cover CJK. If you install the binary by hand on Linux,
install the packages in the table yourself and run `sudo fc-cache -f`.

### Verifying the download

In binary mode the release archive is checked against the release's published
`SHA256SUMS`. A **mismatch** is fatal. A **missing** sums file is also fatal —
those are the same risk with different evidence, and installing a binary nobody
can check, as root, is not a reasonable default. If you are deliberately
installing a release that has no published sums, `--allow-unverified` says so
explicitly.

**`SHA256SUMS` proves the download is intact, not that this project built it.**
It is published by the same release as the binaries, so someone able to replace
a binary could replace its line in `SHA256SUMS` too. Releases after 0.10.0 also
carry a build provenance attestation for every file in `SHA256SUMS` and for
each container image. The attestation is signed through Sigstore with the
release workflow's identity and stored by GitHub, not inside the release. To
check one, use the [GitHub CLI](https://cli.github.com/):

```bash
# A downloaded binary (or SBOM):
gh attestation verify ./polyemesis-<version>-linux-amd64 \
  --repo rainmanjam/polyemesis \
  --signer-workflow rainmanjam/polyemesis/.github/workflows/release.yml

# A container image. Docker Hub and GHCR serve the same digest, so either works:
gh attestation verify oci://ghcr.io/rainmanjam/polyemesis:<version> \
  --repo rainmanjam/polyemesis
```

A pass names the commit and tag the file was built from. A file this project's
release workflow did not build fails, whatever `SHA256SUMS` says. The installer
and the in-app upgrade do not run this check yet, because it needs `gh` and a
GitHub login on the host. They still check `SHA256SUMS` only. 0.10.0 and older
releases have no attestations.

### Installing a specific release

Binary mode installs the **latest release** unless told otherwise, and says
which tag it picked. GitHub never calls a pre-release "latest", so a release
candidate can only be installed by name:

```sh
sudo bash install.sh --mode binary --version v0.11.0-rc.1
```

The tag must look like `v1.2.3` or `v1.2.3-rc.1` and must exist. A tag with no
release is refused rather than replaced by the latest one. Docker mode refuses
`--version`: pin the image tag in `docker-compose.yml` instead.

What it gets right that a hand-rolled `docker run` usually does not: `/udp` on
the SRT port, `stop_grace_period: 45s` so a recording is finalised rather than
truncated, a firewall rule for **udp**/6000, and `CAP_NET_BIND_SERVICE` on the
unit when you choose ACME, without which the `:80` bind fails and issuance
never completes.

It never asks for an admin password. polyemesis has no account until you create
one on the first-run screen, so there is no credential for an installer to
handle. The first-run screen asks for a one-time
[setup code](#the-first-run-setup-code), and the installer's closing summary
prints it. In binary mode it verifies the download against the release's published
`SHA256SUMS` and refuses to install on a mismatch.

### The first-run setup code

A fresh install has no admin account, and the first-run screen is how one is
made. That screen is on whatever port the server listens on, and `install.sh`
opens that port before you have a browser open. Without something more, the
first person to reach the port would become your admin.

So while no admin exists, the server needs a **one-time setup code**, and the
first-run screen asks for it. The server makes the code at startup and writes
it, readable by the service user only, to `setup-code` in the data directory.
It also prints it once in the startup banner:

| Install | Where the code is |
|---|---|
| `install.sh`, binary | the installer's closing summary; `sudo journalctl -u polyemesis \| grep -A2 'setup code'`; `sudo cat /var/lib/polyemesis/setup-code` |
| `install.sh`, docker | the installer's closing summary; `cd /opt/polyemesis && docker compose logs polyemesis`; `docker exec polyemesis cat /data/setup-code` |
| `docker run` / compose | `docker logs polyemesis`; `docker exec polyemesis cat /data/setup-code` |
| from source | the terminal you started it in; `./data/setup-code` |

The code is used up when the admin account is created: the file is deleted and
the code stops working. A restart before then **keeps the same code**, so a
code you already copied still works. A missing or wrong code gets `403`, and
each attempt counts against the per-address setup throttle.

To provision a box unattended, set `POLYEMESIS_SETUP_CODE` in the server's
environment (12 characters or more) and the server uses that code instead of
making one. See [CONFIGURATION.md](CONFIGURATION.md#environment-variables).

An install that already has an admin never has a setup code. Upgrading one
changes nothing.

**If you later lose the admin password, or think it leaked.** `-reset-admin` sets a
new one and signs out every existing session; it touches only the database and
exits before anything binds a port, so it is safe to run against a live server.
On a systemd install, run it as the service user and point it at the same
config and data directory the unit uses. A hand-installed unit passes the data
directory as `--data` while a copied `config.yaml` still says `./data`, so pass
`-data` too. If no database is there, the command stops and prints the path it
looked in. It does not create anything:

```bash
sudo -u polyemesis /usr/local/bin/polyemesis \
  -config /etc/polyemesis/config.yaml -data /var/lib/polyemesis -reset-admin
```

What that does **not** do is end API tokens. Tokens carry no session epoch, so
a password change leaves every one of them working — which is the wrong answer
if the reason you are resetting is that the credentials are compromised. The
command says so rather than leaving you to assume: it lists each surviving token
by name, scope and creation date under `N API TOKEN(S) STILL WORK. A password
change does not end them:`. To end them in the same run, add the second flag:

```bash
sudo -u polyemesis /usr/local/bin/polyemesis \
  -config /etc/polyemesis/config.yaml -data /var/lib/polyemesis -reset-admin -revoke-api-tokens
```

which prints `N API token(s) revoked.` It is opt-in rather than implied because
routine rotation is the common case, and destroying every integration's
credential is the wrong default for that.

**Linux only.** It is bash, systemd, apt and ufw/firewalld, and it exits
immediately anywhere else with `no /etc/os-release — this installer targets
Linux`. macOS installs from the [macOS](#macos) section below; Windows has its
own scripts in [`deploy/windows/`](../deploy/windows/).

The rest of this page is the manual version, and is worth reading if the script
fails or if you want to know what it did.

---

## "I do not have a certificate" — two different certificates

They come up together and neither is a blocker, so it is worth separating them.

### The TLS certificate: polyemesis makes its own

You do not need to obtain one. `tls.mode: selfsigned` generates a local CA and a
leaf at startup, so the connection is encrypted immediately and the only cost is
a browser warning until you install that CA — one command on each platform, in
[TLS.md](TLS.md#trusting-the-self-signed-ca). `acme` is the only mode that needs
a real certificate, and `auto` will not choose it without a public DNS name.

The installer offers the three in descending order — `acme`, `selfsigned`, `off`
— and **preselects `acme` only when the name you passed already resolves to this
machine.** Anything else defaults to `selfsigned`, which needs nothing and always
works. See [what the installer offers, and in what
order](TLS.md#what-the-installer-offers-and-in-what-order) for the decision in
full, including `--check-public-ip` for a box behind NAT.

### The code-signing certificate: not needed to run

The released binaries are **not signed with a paid certificate** and macOS
binaries are **not notarized**. Neither stops them running.

**macOS.** This is the one that could have been a genuine problem: Apple Silicon
requires an arm64 binary to carry *a* signature to execute at all, and the
release cross-compiles darwin binaries on a Linux runner. Go's linker ad-hoc
signs `darwin/arm64` even when cross-compiling, which satisfies that
requirement. Verified by building in a Linux container with the release's own
flags and running the result on Apple Silicon:

```console
$ codesign -dv polyemesis-v0.9.0-darwin-arm64
CodeDirectory v=20400 ... flags=0x20002(adhoc,linker-signed)
$ ./polyemesis-v0.9.0-darwin-arm64 -version
polyemesis v0.9.0
```

The release assets carry the version in their name —
`polyemesis-<tag>-darwin-arm64`, `polyemesis-<tag>-darwin-amd64` — so
substitute the one you downloaded wherever this page says `./polyemesis`.

What is *not* signed is a Developer ID, so the binary is not notarized.
`spctl -a -t execute` reports `rejected` — that answers "would Gatekeeper
approve this for distribution", not "will this run". Gatekeeper enforces on
files carrying `com.apple.quarantine`, which a browser download sets and `curl`
does not. **Download with `curl`, or clear the flag before the first run:**

```bash
xattr -l ./polyemesis-v0.10.0-darwin-arm64          # com.apple.quarantine listed?
xattr -d com.apple.quarantine ./polyemesis-v0.10.0-darwin-arm64
```

Do it before you launch the file, not after. A quarantined binary does not
always put up a dialog: in exploratory testing of 0.10.0 one sat silently in
`_dyld_start` — no output, no error — and clearing the attribute after that
blocked launch did not free it. If a first run prints nothing at all, stop it,
fetch the asset again with `curl -fLO`, check it against `SHA256SUMS`, and run
that copy.

**Windows.** The `.exe` is unsigned, so SmartScreen shows a warning on first
run — *More info → Run anyway*, once. It does not prevent the service from
being registered or started.

**Docker avoids both**, on both platforms, and on macOS you probably want it
anyway: Homebrew's FFmpeg has no libsrt, and multitrack ingest needs it.

---

## Platform maturity

These are not four equal targets, and pretending otherwise would cost you a
weekend. But they are equal on one axis, and separating that from the rest is
the honest way to say it. Same framing as the
[README](../README.md#platform-maturity).

**The shared CI floor, identical on every push for all three operating
systems:** build, vet, the full Go test suite with FFmpeg installed, the binary
started and confirmed serving, and a three-track broadcast pushed through it
with per-band energy measured in each destination's output. Two destinations
take different track selections and the unselected tone must measure 25–40 dB
down, so a wrong mix fails rather than passing quietly.

Everything past that floor is where they diverge:

| Platform | Beyond the shared floor | Operationally |
|---|---|---|
| **Linux (server)** | The race detector, 13 acceptance suites and 3 container suites — none of which run on any other OS | **Primary.** Developed against, deployed, exercised |
| **Docker** | The 3 container suites run against this exact image | **Primary.** Built from this repo, bundling a pinned FFmpeg |
| **macOS** | Nothing further | **Daily driver.** Fine as a workstation and test rig. Homebrew's FFmpeg has no SRT — see below |
| **Windows** | Nothing further | **Unproven.** No live broadcast to a real platform, no exercise of the service wrapper or installer on a real host, and one known unresolved defect — recording truncation on service stop. The intermittent Go runtime abort (#440) this row used to name was traced and fixed in 0.9.0 — see the notes below |

**On the recording truncation.** This table filed it as Windows-only, and that
was wrong: it happened on Linux too, and had since the shared SRT listener was
introduced. `Manager.Stop` closed every established publisher *before* stopping
the engines, so the relay went quiet while the recorder's FFmpeg was still
blocked reading it — and an FFmpeg blocked in a read never reaches its SIGTERM
check. It missed the grace period, was killed, and the container's trailer was
never written. Measured on a live host: the file did not grow by one byte
across the stop, and `ffprobe` reported no duration on nearly two minutes of
footage.

That is fixed, and `scripts/acceptance-recording-stop.sh` holds it fixed. The
same truncation had a second route that the shutdown ordering could not reach:
a recorder or file destination stopped *after* its publisher had already left —
the last segment once an ingest ended, turning recording off, `docker stop` on
an idle server, the Stop button on a file destination. The feed was quiet
before any signal was sent. Now, when a stopping consumer has not exited within
0.75s on a silent feed, the relay sends it the packet it is waiting for. It exits
in a fraction of a second with its file finalised
(`TestARecorderStoppedOnAQuietFeedFinalisesItsFileInsteadOfBeingKilled`,
`TestAFileDestinationStoppedOnAQuietFeedFinalisesItsFile`). What
is **not** established is whether Windows was failing for the same reason. The
mechanism is not platform-specific, so it may well have been — but nobody has
run the suite there, so the row above still says what it says.

The distinction that matters for choosing: Windows is **tested, not operated**.
The broadcast path demonstrably works there and that job has already caught
Windows-only bugs — a `file://` URL corrupted by path separators, TLS keys left
world-readable because `os.FileMode` does nothing on Windows. What has never
happened is somebody running a real show on it.

If you are choosing where to run this, run it on Linux.

---

## The FFmpeg requirement

Two separate checks, and they fail differently:

**Version — 8.0 or later, enforced.** polyemesis probes `ffmpeg -version` before
it opens the database and **refuses to start** on anything older, with a message
naming the binary, the version it found, and the three ways past it: FFmpeg 8
from your platform, the installer's pinned static build, or the Docker image.
The floor is 8.0 because Enhanced RTMP multitrack and two-track FLV need a
recent FFmpeg, and because 8.x and 9.x are what polyemesis ships and tests —
CI runs the latest release of each line.

**SRT — the reliable path to multitrack ingest, not enforced.** A build without
libsrt starts fine and warns. You can reach the UI and switch ingest to RTMP,
but *classic* RTMP carries a single stereo pair, so per-destination audio routing
has nothing to route from.

Enhanced RTMP is the exception, and it is a real one: it carries multiple audio
tracks and polyemesis ingests them. It is not an equal substitute, though —
that path is verified with an FFmpeg publisher on every supported version, and
has **not** been confirmed with OBS publishing. Since OBS is what most
readers here are using, treat E-RTMP as a route worth trying rather than a
replacement for SRT.

Check both, on every platform:

```bash
ffmpeg -version | head -1
ffmpeg -protocols | tr ' ' '\n' | grep -x srt      # must print: srt
```

> Use the exact match. `ffmpeg -protocols | grep srt` is **misleading** —
> every build lists `srtp` (Secure RTP), a different protocol that happens to
> contain the substring.

### Which builds have libsrt

Checked 2026-07-26. **"Ran the check"** means the `-protocols` command above was
executed against that build. Everything else is read off a package index or a
published feature list — so run the check yourself rather than trusting the row.

| Source | libsrt |
|---|---|
| Docker image in this repo | yes — the build asserts it, and it was run |
| [BtbN](https://github.com/BtbN/FFmpeg-Builds/releases) static builds, **Linux** | yes — ran the check |
| Ubuntu 24.04 / Debian 13 `apt install ffmpeg` | advertised in the package build flags; not run |
| [BtbN](https://github.com/BtbN/FFmpeg-Builds/releases) static builds, **Windows** | same recipe as their Linux asset, but no Windows asset was downloaded or run |
| [gyan.dev](https://www.gyan.dev/ffmpeg/builds/) Windows builds | listed among the *essentials* build's externals; not downloaded or run |
| **Homebrew `ffmpeg` on macOS** | **no** — `srt` is not among the formula's dependencies, and the check was run |
| [johnvansickle.com](https://johnvansickle.com/ffmpeg/) static builds | not advertised; run the check before relying on it |

If your build has no SRT, polyemesis starts anyway and warns, so you can reach
Settings and switch the ingest to RTMP. But *classic* RTMP carries a single
stereo pair, so per-destination audio routing has nothing to route from.

Three ways out, in the order most people should try them: a build configured
with `--enable-libsrt`, one of the static builds above, or the Docker image —
which bundles one and asserts it at build time.

A fourth exists if your encoder speaks **Enhanced RTMP**, which does carry
multiple audio tracks: polyemesis ingests those and the routing works normally,
with no libsrt anywhere. The caveat is what keeps it fourth rather than first —
verified with FFmpeg publishing, and unconfirmed with OBS.
If your encoder is OBS, fix the FFmpeg build instead.

**Hardware encoders — nothing to install, nothing to configure.** Do *not* go
looking for a build with NVENC or VA-API compiled in on the strength of
`ffmpeg -encoders`: that list is what the binary was compiled with, not what
your machine can do, and a stock Ubuntu FFmpeg advertises all four vendors on a
box with no GPU. polyemesis test-encodes a frame with each one at startup and
offers only what worked. If you have a GPU you want it to reach — especially in
a container, where it has to be passed in explicitly — see
[docs/HARDWARE.md](HARDWARE.md).

---

## Docker

The least that can go wrong: the image bundles a pinned FFmpeg with SRT, so
nothing on the host matters except Docker itself.

**Prerequisites.** Docker Engine 20.10+ (or Docker Desktop). Nothing else — no
Go, no Node, no FFmpeg on the host.

**FFmpeg.** Pinned in the `Dockerfile` to a specific Alpine package version, not
floating. `apk add ffmpeg` would resolve to whatever the branch holds on the day
you build, which makes a rebuild months later a different product under the same
tag — and the thing that drifts is the transcoder, where a behaviour change
surfaces as a broken stream rather than a build error. The Dockerfile documents
how to bump it deliberately, and fails the build if the resulting FFmpeg has no
SRT.

**Install.**

```bash
git clone https://github.com/rainmanjam/polyemesis
cd polyemesis
docker compose up -d
docker compose logs -f
```

Open <http://localhost:8080> and create the admin account on the first-run
screen, with the [setup code](#the-first-run-setup-code) from
`docker compose logs polyemesis` (or `docker compose exec polyemesis cat
/data/setup-code`).

**What the compose file publishes**, and why each one:

| Port | Why |
|---|---|
| `8080/tcp` | web UI and API |
| `6000/udp` | SRT ingest — **UDP**. Omitting `/udp` is the classic reason an SRT ingest silently receives nothing. |
| `1935/tcp` | RTMP ingest, the fallback for encoders that cannot do SRT |
| `80/tcp` | **ACME only**, and shipped commented out — see below |

Both ingest ports are published **once, for the whole install.** Adding a second
programme never means publishing another port or restarting the container: every
source arrives on the same listener and is told apart by its publish token (SRT)
or stream key (RTMP). That is the point of
[DESIGN-ONE-PORT-ONLY.md](DESIGN-ONE-PORT-ONLY.md) — editing
`docker-compose.yml` to add a source was a real cost it removed.

**Port 80 and Let's Encrypt.** If you want polyemesis to obtain its own
certificate (`tls.mode: acme`, or `auto` resolving to it), HTTP-01 validation
must reach `http://<hostname>/.well-known/acme-challenge/…` on port 80 from the
public internet. That needs the port *published on the host*, not merely
`EXPOSE`d in the image. Uncomment both the `- "80:80"` line and the config mount
in `docker-compose.yml`, then put your TLS block in `config.yaml`.

It ships commented out because publishing `:80` unconditionally makes
`docker compose up` fail outright on any host that already runs a web server,
and the default configuration is plain HTTP with no certificate at all — so the
port would buy nothing and cost a bind error. No other TLS mode needs it.

The container runs as UID 10001, not root, which normally raises the question of
whether it can bind a port below 1024 at all. It can: Docker sets
`net.ipv4.ip_unprivileged_port_start=0` inside containers, so no added
capability and no `user: root` is required. (Checked against Docker Engine 29.)

**Data.** Everything that must survive a container replacement lives in the
`polyemesis-data` volume mounted at `/data`: the SQLite database, `secret.key`
(which decrypts your stored OAuth tokens), recordings, and `tls/` (the local CA
your browsers have been told to trust, plus the ACME cache that keeps a redeploy
from re-issuing against Let's Encrypt's rate limits). Back it up.

**As a service.** `restart: unless-stopped` is already in the compose file; the
Docker daemon's own startup handles boot.

---

## Linux (bare metal or VM)

### Read this table first

polyemesis needs FFmpeg 8.0 or later. Ubuntu 26.04 ships it; several other
current server distributions ship less, and `apt install ffmpeg` on them
produces a binary polyemesis will refuse to start against. The installer's
pinned static build (below) is the quick way past that on any of them.

| Distribution | Stock FFmpeg | polyemesis |
|---|---|---|
| Ubuntu 22.04 LTS (jammy) | **4.4.2** | **refuses to start** |
| Debian 12 (bookworm) | **5.1.9** | **refuses to start** |
| Ubuntu 24.04 LTS (noble) | **6.1.1** | **refuses to start** |
| Debian 13 (trixie) | **7.1.5** | **refuses to start** |
| Alpine 3.20 / 3.21 / 3.22 | **6.1.1 / 6.1.2 / 6.1.2** | **refuses to start** |
| Ubuntu 26.04 LTS | 8.0.1 | works |
| Alpine 3.23 / 3.24 | 8.0.1 / 8.1.4 | works — 8.1.4 is what the shipped image pins; CI runs the latest 8.x |
| Homebrew | 9.1 | works — CI runs the latest 9.x (9.1) |
| Alpine edge, Debian sid, Arch | 9.0.2 | works; avoid 9.0.0 and 9.0.1 (below) |
| RHEL / Rocky / AlmaLinux | not in the base repositories at all | see below |
| Fedora, Arch, openSUSE | not checked | verify for your release |

Checked against the distro package indexes on 2026-07-26 (`packages.ubuntu.com`,
`packages.debian.org`, `pkgs.alpinelinux.org`); the Ubuntu 26.04 row with
`apt-cache policy ffmpeg` in `ubuntu:26.04` on 2026-10-31; the Homebrew row with
`brew info ffmpeg` on 2026-11-30; Alpine 3.24's 8.1.4 with `apk policy ffmpeg` on
2026-12-09. Versions move; if your release
is not in this table, or you are reading this much later, run
`apt-cache policy ffmpeg` (or your equivalent) and check the number yourself
rather than trusting the row.

**8.x and 9.x are the tested versions, and the only supported ones.** The
`Dockerfile` pins `FFMPEG_VERSION=8.1.4-r0`, the version Alpine 3.24 serves on
linux/amd64 and linux/arm64, and the host test suites pin BtbN's dated release/8.1
build, by sha256, on Linux and Windows. The `ffmpeg-compat` workflow runs the
FFmpeg-using packages against the latest 8.x and the latest 9.x release. Nothing
older is tested, which is why nothing older is accepted.

**9.0.2 and 9.1 work; 9.0.0 and 9.0.1 do not belong in production.** Every
package that runs FFmpeg passes on 9.0.2 (measured 2026-10-29, Linux and macOS)
and on 9.1 (BtbN's n9.1 build, in CI from 2026-11-28), and the `ffmpeg-compat`
workflow re-checks the latest 9.x, beside the latest 8.x, on every change to
those packages. 9.0 and 9.0.1 shipped a scheduler change that can misorder
output, end streams early and use extreme memory. FFmpeg reverted it in 9.0.2
([9d4ca2122](https://github.com/FFmpeg/FFmpeg/commit/9d4ca2122)), and
polyemesis prints a startup warning when it finds either release. The Docker
image stays on 8.1 until a stable Alpine branch packages 9.x. See
[`investigations/ffmpeg-9-upgrade-risk.md`](investigations/ffmpeg-9-upgrade-risk.md).

On RHEL and its rebuilds FFmpeg is not shipped at all for licensing reasons —
RPM Fusion is the usual source. Verify the version it gives you before relying
on it.

### If your distro is too old, pick one of three

**1. A newer distro.** Ubuntu 26.04 LTS clears the floor from the stock
repositories, with libsrt included. This is the least ongoing work.

**2. A static FFmpeg build.** Does not touch your system packages and does not
need a distro upgrade. [BtbN's builds](https://github.com/BtbN/FFmpeg-Builds/releases)
include libsrt:

```bash
# The pinned tag, asset names and hashes live in one file of plain KEY=value
# lines; load it. For arm64 use FFMPEG_9_1_LINUX_ARM64_* in place of ..._AMD64_*.
curl -fsSL -o ffmpeg-pin.env \
  https://raw.githubusercontent.com/rainmanjam/polyemesis/main/.github/ffmpeg-pin.env
. ./ffmpeg-pin.env
curl -fsSL -o ffmpeg.tar.xz \
  "https://github.com/BtbN/FFmpeg-Builds/releases/download/$FFMPEG_BTBN_TAG/$FFMPEG_9_1_LINUX_AMD64_ASSET"
echo "$FFMPEG_9_1_LINUX_AMD64_SHA256  ffmpeg.tar.xz" | sha256sum -c -
tar xf ffmpeg.tar.xz
sudo install -m755 ffmpeg-*/bin/ffmpeg ffmpeg-*/bin/ffprobe /usr/local/bin/

/usr/local/bin/ffmpeg -protocols | tr ' ' '\n' | grep -x srt
```

The tag is a **month-end** release, which BtbN keeps for about two years. The
dailies in between are deleted after about two weeks, and the `latest` release
serves a different build every day. The pin file also names the 8.1 line, which
is what `install.sh` installs. These are glibc builds — they will not run
on Alpine or musl.

If you would rather not put them on `PATH`, point the config at them instead:

```yaml
ffmpeg:
  binary: /opt/ffmpeg/bin/ffmpeg
  probe:  /opt/ffmpeg/bin/ffprobe
```

Note that [John Van Sickle's static builds](https://johnvansickle.com/ffmpeg/),
the other well-known set, do **not** advertise libsrt in their published
configuration. If you use them, run the protocol check before you rely on
multitrack ingest.

**3. Docker.** See the section above. On an old host this is often the shortest
path, since the FFmpeg problem stops being a host problem.

### Install the binary

Prerequisites for building from source: **Go 1.27.0+** (the floor in `go.mod`;
the official Go images set `GOTOOLCHAIN=local`, so an older toolchain fails
rather than silently upgrading itself) and **Node 20.19+ or 22.12+** (Vite 8's
requirement). Neither is needed to *run* the result.

```bash
git clone https://github.com/rainmanjam/polyemesis
cd polyemesis
make build                 # builds the UI, embeds it, produces ./polyemesis
./polyemesis -data ./data
```

Open <http://localhost:8080> and create the admin account. The first-run screen
asks for the [setup code](#the-first-run-setup-code) the server printed in that
terminal; it is also in `./data/setup-code`.

**On the box itself.** That run binds **loopback only**. With no `config.yaml`
and no `-addr`, the listen address is `127.0.0.1:8080` (`DefaultAddr` in
`internal/config/config.go`), so `localhost` works where the binary is running
and nothing reaches it from your laptop. No firewall rule fixes that, because
nothing is listening on the external interface to be let through.

It is deliberate. The old default was `":8080"` — every interface — with
`tls.mode` defaulting to `off`, so the shipped do-nothing configuration served a
login form and its session cookie in cleartext to the whole network, and the
only thing between that and an operator was a warning in a boot log they had
already scrolled past. Narrowing the default makes the exposure something
somebody typed.

So type it. Either on the command line:

```bash
./polyemesis -addr :8080 -data ./data
```

or in `config.yaml`:

```yaml
addr: "0.0.0.0:8080"
```

Both keep the startup warning about plaintext on a public bind, which is the
point of them. Note that `config.example.yaml` ships `addr: "127.0.0.1:8080"`,
so copying the example — the usual way a new install gets a config — does not
widen the bind on its own.

The third option is to widen nothing. If the box is reachable over SSH, leave it
on loopback and forward the port:

```bash
ssh -L 8080:127.0.0.1:8080 you@your-server
```

then open <http://localhost:8080> on your own machine. That is the shape
[CONFIGURATION.md](CONFIGURATION.md#connecting-accounts-without-a-public-address)
describes, and the one case where `tls.mode: off` is genuinely safe — SSH is
carrying the encryption.

The service and container paths never see this, because both name an address
explicitly: `deploy/polyemesis.service` passes `--addr :8080` and the image's
`CMD` is `["-addr", ":8080", "-data", "/data"]`. A flag or a config key beats
the default.

### Run it as a service

A hardened systemd unit ships in
[`deploy/polyemesis.service`](../deploy/polyemesis.service). Run this from the
clone you built in — it copies three files out of it:

```bash
sudo cp polyemesis /usr/local/bin/
sudo useradd --system --home /var/lib/polyemesis --shell /usr/sbin/nologin polyemesis
sudo mkdir -p /var/lib/polyemesis /etc/polyemesis
sudo chmod 0750 /var/lib/polyemesis    # holds stream keys -- see #297
sudo chown polyemesis:polyemesis /var/lib/polyemesis
sudo cp config.example.yaml /etc/polyemesis/config.yaml
sudo cp deploy/polyemesis.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now polyemesis
journalctl -u polyemesis -f
```

**With a downloaded release binary instead of a clone,** the file is named
`polyemesis-<tag>-linux-<arch>`, not `polyemesis`, so the first line becomes
`sudo install -m 0755 polyemesis-v0.10.0-linux-amd64 /usr/local/bin/polyemesis`
(with your tag and architecture). Take `config.example.yaml` and
`deploy/polyemesis.service` from the same tag.

**The `chmod 0750` is not decoration.** `mkdir` makes the directory `0755`
under the usual umask, and it holds `secret.key` and a database of sealed stream
keys. The unit's `UMask=0077` covers what the service creates *inside* it, not
the directory you made by hand.

The unit passes `--addr :8080` and `config.example.yaml` sets `tls.mode: auto`,
which resolves to self-signed — so this install answers on
`https://<host>:8080`, with a certificate warning until you
[install the CA](TLS.md#trusting-the-self-signed-ca).

Three details in that unit are load-bearing:

- **`KillMode=mixed` with a 45 s stop timeout.** polyemesis signals its FFmpeg
  children and gives them time to finish. On SIGTERM, FFmpeg flushes and
  finalises its output — that is the difference between a playable recording and
  a truncated one, and between a clean disconnect and a platform that thinks you
  dropped. Letting systemd kill the whole cgroup immediately cuts a recording off
  mid-write.

  It also does something you only notice when it is missing. polyemesis puts each
  FFmpeg child in its **own process group**, so that stopping one destination
  stops its helpers and a Ctrl-C reaches polyemesis rather than killing its
  children out from under it mid-write. The cost of that isolation is that a
  polyemesis which is *killed* rather than asked to stop — the OOM killer, a
  `kill -9`, a cancelled job — signals nothing on the way out, and its encoders
  keep running, reparented to `init`, still holding the relay ports they were
  reading. `KillMode=mixed` is what closes that: systemd SIGKILLs the whole cgroup
  when the unit stops for any reason.

  **So if you run polyemesis outside systemd** — in the foreground while
  developing, or in a container whose entrypoint is a shell rather than
  polyemesis itself — nothing reaps those encoders for you. Check with `pgrep -a
  ffmpeg` after an abrupt exit. Under the shipped unit there is nothing to do.
- **No `CAP_NET_BIND_SERVICE` by default.** The service runs unprivileged, so it
  cannot bind ports below 1024. With `tls.mode: auto` resolving to `selfsigned`
  that is harmless — you get a warning that `:80` could not be bound for the
  HTTP→HTTPS redirect and HTTPS serves normally. With `mode: acme` it is not
  harmless: issuance will never complete. Uncomment the `AmbientCapabilities`
  block in the unit file.
- **`ProtectProc=invisible`, and the host half you have to supply.** A
  destination's RTMP target is `rtmp://host/app/<streamKey>`, and it reaches
  FFmpeg as a command-line argument. polyemesis masks that command line
  everywhere it renders it and cannot mask the kernel's copy: on a stock Linux
  host, `/proc/<pid>/cmdline` and plain `ps` are readable by every local
  account. `ProtectProc=invisible` hides other users' processes from this unit's
  view; the complement is `hidepid=2` on `/proc` itself. On a single-operator
  VPS this costs nothing and matters little. On a box with other people's shell
  accounts on it, it is the difference between a stream key that is yours and
  one that is everybody's.

### Behind a reverse proxy

If nginx, Caddy or Traefik already terminates TLS, set `trustProxyHeaders: true`
and leave `tls.mode: auto` — it deliberately resolves to `off`, so polyemesis
does not bind `:80` and does not compete with the proxy for ACME challenges.
The forwarded headers (`X-Forwarded-Proto`, `-Host`, `-For`, `X-Real-IP`) are
believed only from loopback and from `trustedProxies`; list the proxy there if
it is not on the same host. In Docker mode a proxy on the host reaches the
container as `172.17.0.1`, not loopback, so it must be listed. An unlisted proxy
leaves the session cookie without `Secure` and OAuth redirect URIs on the
internal `http://` address.

**Bind the plaintext port to loopback, in the unit, not only in
`config.yaml`.** The shipped `polyemesis.service` passes `--addr :8080`, and a
flag beats the file, so `addr: "127.0.0.1:8080"` in `config.yaml` alone leaves
the port public. Edit `ExecStart` to `--addr 127.0.0.1:8080`, then
`sudo systemctl daemon-reload && sudo systemctl restart polyemesis`.
There is a worked config in
[`deploy/nginx.conf.example`](../deploy/nginx.conf.example).

**Give polyemesis a hostname of its own and proxy `/`.** It cannot be served
from a sub-path of another site (`https://example.com/polyemesis/`): the
console requests its API, assets, WebSocket and HLS preview by absolute path,
so behind a prefix those requests land on the other site's root and the page
loads blank. `polyemesis.example.com` with `location /` works; see
[TLS.md → Behind a reverse proxy](TLS.md#behind-a-reverse-proxy).

SRT and RTMP ingest are **not HTTP** and cannot be proxied by nginx's HTTP
server. Open those ports on the firewall so encoders reach polyemesis directly.

---

## macOS

Developed on daily, so it works — but read the SRT paragraph, because the
default Homebrew install cannot do multitrack ingest.

**Prerequisites.** Homebrew. Go 1.27.0+ and Node 20.19+/22.12+ if building from
source. Apple Silicon and Intel both fine.

### FFmpeg on macOS: the version is fine, SRT is not

`brew install ffmpeg` gives you a current FFmpeg — 9.0 as of 2026-10-31, past
the 8.0 floor. But the Homebrew bottle is **built without libsrt**. Its
formula lists `dav1d, lame, libvmaf, libvpx, openssl@3, opus, sdl2-compat,
svt-av1, x264, x265` as dependencies; `srt` is not among them, and the protocol
check above prints nothing on a stock Homebrew install. (Verified against a live
Homebrew install on 2026-07-26, not inferred from the formula alone.)

polyemesis will start and warn. Ingest will work over RTMP only, which means one
stereo pair and nothing for the mix matrix to route.

Three ways out:

**1. The homebrew-ffmpeg tap, with SRT.** Builds from source, so budget time:

```bash
brew uninstall ffmpeg                     # the core formula, if installed
brew tap homebrew-ffmpeg/ffmpeg
brew install homebrew-ffmpeg/ffmpeg/ffmpeg --with-srt
ffmpeg -protocols | tr ' ' '\n' | grep -x srt
```

The tap's formula exposes `option "with-srt"` and passes `--enable-libsrt`.

**2. Docker Desktop.** The image bundles an FFmpeg with SRT, so the host's
FFmpeg stops mattering. Note that SRT ingest arrives over UDP into a VM here —
fine for development, not what you would ship.

**3. Build FFmpeg yourself** with `--enable-libsrt`.

### Install

```bash
git clone https://github.com/rainmanjam/polyemesis
cd polyemesis
make build
./polyemesis -data ./data
```

Then <http://localhost:8080>. As on Linux, that run binds `127.0.0.1:8080` and
is reachable only from this Mac — see [on the box
itself](#install-the-binary) above for why, and for `-addr :8080` /
`addr: "0.0.0.0:8080"` if you want another machine on the LAN to reach it.

### Run it at login, or at boot

launchd. The job below points at two files that nothing above creates — the
binary in `/usr/local/bin` and a `config.yaml` — so make both first. **The
config file is not optional:** a `-config` path given explicitly and missing
is a refusal to start (since 0.9.0, so a typo cannot boot a second, empty
install), and under `KeepAlive` that refusal is a crash loop, logged once
every ten seconds to `/tmp/polyemesis.log`.

```bash
# From the clone you built in (use the release asset's name if you downloaded one)
sudo mkdir -p /usr/local/bin
sudo install -m 0755 ./polyemesis /usr/local/bin/polyemesis
mkdir -p "$HOME/Library/Application Support/polyemesis"
cp config.example.yaml "$HOME/Library/Application Support/polyemesis/config.yaml"
```

`config.example.yaml` binds `127.0.0.1:8080` with `tls.mode: auto`, which on a
Mac with no public hostname resolves to self-signed — so the console is at
<https://localhost:8080>, not `http://`. `-data` in the plist overrides the
example's `dataDir`.

For a per-user agent that starts at login, write
`~/Library/LaunchAgents/dev.polyemesis.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>            <string>dev.polyemesis</string>
  <key>ProgramArguments</key>
  <array>
    <string>/usr/local/bin/polyemesis</string>
    <string>-config</string>
    <string>/Users/YOU/Library/Application Support/polyemesis/config.yaml</string>
    <string>-data</string>
    <string>/Users/YOU/Library/Application Support/polyemesis</string>
  </array>
  <key>RunAtLoad</key>        <true/>
  <key>KeepAlive</key>        <true/>
  <!-- Homebrew is not on a launchd job's default PATH, and polyemesis looks
       for ffmpeg there. Without this it exits at startup saying ffmpeg is
       missing, on a machine where ffmpeg plainly works in your shell. -->
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>
  </dict>
  <key>StandardOutPath</key>  <string>/tmp/polyemesis.log</string>
  <key>StandardErrorPath</key><string>/tmp/polyemesis.log</string>
</dict>
</plist>
```

```bash
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dev.polyemesis.plist
launchctl print gui/$(id -u)/dev.polyemesis
```

A LaunchAgent stops when you log out. For a machine that should stream whether
or not anyone is logged in, put the same plist in
`/Library/LaunchDaemons/`, own it `root:wheel` with mode `644`, and load it with
`sudo launchctl bootstrap system …` — and give the daemon a data directory it
can actually write, not one under a user's home.

macOS will ask for a firewall exception the first time polyemesis binds its
ingest ports. Approve it, or nothing external reaches the encoder.

---

## Windows

**Read this first.** Windows builds and runs, and is not broadcast-tested. CI
runs the full Go suite on `windows-latest` with FFmpeg installed on every push,
then starts the binary and checks it answers `/health` — and that job has caught
real Windows-only bugs, including a `file://` URL corrupted by path separators
and TLS keys left world-readable because `os.FileMode` does nothing there.

What remains unverified is *operation*: nobody has run a real broadcast through
it on Windows, and the service-stop recording truncation below is a known
unresolved problem. The Service Control Manager wrapper, process-group teardown
and installer scripts have never been exercised on a live host. If this needs to
work today, use Linux or Docker.

**Prerequisites.** Windows 10 / Server 2019 or newer, x86-64. Go 1.27.0+ and
Node 20.19+/22.12+ if you are building the binary yourself.

### FFmpeg on Windows: this part is straightforward

Unlike macOS, the mainstream Windows builds **do** include libsrt:

- **[gyan.dev](https://www.gyan.dev/ffmpeg/builds/)** — libsrt is in the
  *essentials* build, so you do not need the much larger *full* one. Also
  available as `winget install Gyan.FFmpeg`.
- **[BtbN](https://github.com/BtbN/FFmpeg-Builds/releases)** — take a
  `win64-gpl` asset. libsrt is part of the build recipe.

Unzip somewhere stable, add the `bin` directory to `PATH` (or point
`ffmpeg.binary` and `ffmpeg.probe` at it in `config.yaml`), then verify in
PowerShell:

```powershell
ffmpeg -version | Select-Object -First 1
(ffmpeg -protocols) -split '\s+' -contains 'srt'    # must be True
```

Avoid the Microsoft Store and Chocolatey's `ffmpeg-shared` unless you have run
that protocol check against them — an FFmpeg without SRT is the single most
likely reason multitrack ingest fails on a fresh Windows box.

### Build the binary

`make release` cross-compiles `windows/amd64` and `windows/arm64` along with
Linux and macOS, and writes them to `dist/` with the `.exe` suffix. It builds
the UI first, so `go:embed` picks up the real assets rather than the
placeholder:

```bash
make release
ls dist/polyemesis-*-windows-*.exe
```

To build just the one target:

```bash
make ui
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w" -o polyemesis.exe ./cmd/polyemesis
```

Either works from Linux or macOS just as well as from Windows — there is no
cgo. Building the UI first is the step that matters: skip it and you get a
binary that serves the placeholder page.

### Register it with the Service Control Manager

A console window you have to stay logged in to is not a deployment. The
installer scripts and the full account, firewall and troubleshooting notes live
in [`deploy/windows/`](../deploy/windows/):

```powershell
# elevated PowerShell
.\install.ps1 -BinaryPath .\polyemesis.exe
```

Read [`deploy/windows/README.md`](../deploy/windows/README.md) before running
it — particularly the service-account section, because an account that lacks
*Modify* on the data directory produces a service that starts cleanly and then
fails the first time it writes a recording.

Four Windows-specific things worth knowing up front:

- **The intermittent Go runtime abort (#440) is fixed, from 0.9.0.** The
  process had ended with `fatal error: found pointer to free object` on
  windows-latest, during the test suite rather than in a broadcast. It was
  traced to engine methods that refused a nil receiver by dereferencing it: on
  Windows that is a hardware access violation, and Go's recovery from one can
  write into the adjacent heap. Those methods now refuse with an explicit check,
  and the issue is closed. It is named here because earlier versions of this
  page, and of the release notes, listed it as unresolved — if you are running
  0.8.x or older on Windows, it still applies to you.

- **A service stop truncates an in-progress recording.** The graceful stop is a
  `CTRL_BREAK_EVENT`, and Windows delivers those only through a console, which a
  service does not have. The supervisor therefore terminates FFmpeg outright and
  the container is never finalised. Stop the recording from the web UI and let
  it finalise before stopping the service. Running interactively from a console
  is not affected.
- **The data directory belongs under `C:\ProgramData`, not `Program Files`.**
  `Program Files` is read-only to services by design, and this directory is
  written to constantly.
- **Port 80 is often already taken by `http.sys`** (IIS, WinRM, or anything
  else using the HTTP Server API). Ports below 1024 are not privileged on
  Windows the way they are on Unix, but they are frequently claimed. If
  polyemesis terminates TLS it also tries to bind `:80`; that failing is a
  warning and HTTPS keeps serving, but ACME issuance will never complete.

---

## Verifying the install

Same on every platform — but **not the same address on every install**, so set
it first. Pick the row that matches how you installed:

| You installed with | `POLYEMESIS_URL` |
|---|---|
| `install.sh`, either mode, taking its defaults (self-signed TLS, offered 443) | `https://localhost` |
| `install.sh` where you kept port 8080, or the hand-installed unit in [Run it as a service](#run-it-as-a-service) with `config.example.yaml` (`tls.mode: auto` resolves to self-signed) | `https://localhost:8080` |
| `./polyemesis` with no `config.yaml`, or `docker compose` from a clone of this repository | `http://localhost:8080` |

```bash
export POLYEMESIS_URL=https://localhost      # from the table above
curl -fsSk "${POLYEMESIS_URL:?set it from the table above}/api/v1/health"
```

`-f` is the part that matters: without it a refused connection or an error
status prints nothing and exits 0, which is easy to read as "fine". `-k`
accepts the self-signed certificate — reasonable for a check made on the box
itself; from elsewhere, install `<dataDir>/tls/ca.crt` instead (see
[TLS.md](TLS.md)). An `http://` address ignores it.

The health endpoint is unauthenticated on purpose, so it works before you have
signed in and from a container healthcheck. Point monitoring at this exact
path. `/healthz`, `/health`, `/livez` and `/readyz` are not health checks here:
they answer `404` with a body naming `/api/v1/health`, so a monitor pointed at
one of them fails on its first probe instead of passing without checking
anything.

Then confirm in the UI what polyemesis actually detected. *Settings → Ingest*
carries three badges: the FFmpeg version, `srt yes/no`, and `x264 yes/no`. If
`srt` reads `no`, no amount of OBS configuration will fix it — go back to your
platform's FFmpeg section.

The startup log carries the same facts:

```text
ffmpeg detected version=… path=… srt=true
tls mode=… hostname=…
```

---

## Ports

| Port | Protocol | Needed when |
|---|---|---|
| 8080 | TCP | always — web UI and API. Configurable via `addr`, which defaults to `127.0.0.1:8080` — **loopback only**, so nothing off the box reaches this port until you set `addr` or pass `-addr`. See [Install the binary](#install-the-binary). |
| 6000 | **UDP** | SRT ingest. The default; changeable in *Settings → Ingest*. |
| 1935 | TCP | RTMP ingest, only if you use the fallback. One port however many RTMP sources you run. |
| 80 | TCP | only for `tls.mode: acme` (HTTP-01 validation), plus the HTTP→HTTPS redirect whenever polyemesis terminates TLS |
| 443 | TCP | whenever polyemesis terminates TLS for browsers. Serving TLS on 8080 works, but every visitor has to type the port and `http://` redirects carry it too — so the server **warns at startup** when TLS is on and `addr` is not `:443`. Keep another port only if something in front of this box terminates TLS on 443, or the port is deliberate. |

> **The startup warning about `:443` is not an error.** `internal/config`'s
> `TLSPortWarning` prints it once at startup whenever TLS is being served and
> the port read out of the listen address is neither `443` nor absent (see
> `TLSPortWarning` and `ListenPort` in `internal/config/config.go`) — so
> `0.0.0.0:443` silences it just as `:443` does, and nothing else does.
>
> **On a systemd install, `addr:` in `config.yaml` changes nothing.** The
> warning says to set `addr: ":443"` in `config.yaml`, and on the installs most
> people have that is not where the port comes from. `deploy/polyemesis.service`
> passes the address as a flag, `--addr :8080`. So does a unit `install.sh`
> wrote before the release after 0.10.0 (`--addr :<the port you chose>`). A
> flag beats the file, because `main.go` applies `-addr` after loading
> `config.yaml`. Edit the file, restart, and the server comes back on the same
> port. The warning then ends by saying the address came from `--addr`.
> **Change the flag instead:** `sudo systemctl edit --full polyemesis` and
> change `--addr` on the `ExecStart` line, or delete it and let `addr:` decide.
> A unit `install.sh` writes now has no `--addr`: there `addr:` in
> `config.yaml` is the one setting, and editing it is enough.
>
> The containers split. The repository's `docker-compose.yml` runs the image's
> own `CMD`, which is `-addr :8080`, so there too the flag wins — override
> `command:`. The compose file `install.sh --mode docker` writes replaces the
> command with `-config /config.yaml` alone, so there `addr:` in `config.yaml`
> *is* what counts; change it together with the `ports:` mapping and the
> `healthcheck:` port beside it.
>
> **Then the capability.** The unit runs unprivileged and cannot bind a port
> below 1024 without `AmbientCapabilities=CAP_NET_BIND_SERVICE`, and
> `install.sh` grants that **conditionally** — only when `tls.mode` is `acme`,
> or the port chosen *at install time* is 443 or 80 (the `caps` case in
> `install_binary_mode`, `scripts/install.sh`). So an operator who declined the
> installer's "Serve HTTPS on 443?" offer and later moves `--addr` to `:443`
> gets a unit with no capability and a service that fails to bind. Add both
> lines to the unit in the same edit, or use one of the alternatives the
> `--- TLS ---` comment block in `deploy/polyemesis.service` lists (the
> `net.ipv4.ip_unprivileged_port_start` sysctl, or a port forward).
>
> The operator this warning is really for is the one with a hand-written unit,
> an Ansible role or a compose file: they set `tls.mode`, get a working server
> on 8080, and nothing else would ever tell them their visitors need a port.

The ingest listeners bind `0.0.0.0` regardless of `addr`, so restricting `addr`
to loopback for a reverse-proxy deployment does not restrict ingest. Set an SRT
passphrase in *Settings → Ingest*: without one your stream crosses the network
in the clear. RTMP has no equivalent — its stream key authenticates the
publisher but encrypts nothing, so the RTMP port is the one to keep off the
public internet if you have the choice.

## Removing it

The scripted install writes an `uninstall.sh` beside the install, in both modes:

```
sudo /opt/polyemesis/uninstall.sh
```

It removes what the installer added — the service, the unit file, the binary or
container, and the config directory — and **keeps your data**, because that
directory holds the database, your recordings, and `secret.key`. It prints the
one command that removes it, `sudo /opt/polyemesis/uninstall.sh --remove-data`,
so destroying it is a decision you make rather than one made for you.

**It takes two flags, and it has two refusals.** Both matter if you are running
it from anything other than a shell you are sitting in front of.

```
usage: uninstall.sh [--force] [--remove-data]

  --force        do not ask, and do not refuse while a broadcast is on air
  --remove-data  also delete $DATA_DIR (database, secret.key, recordings)
```

That usage is the systemd-mode script's. The Docker-mode script takes the same
two flags, but its second line reads `--remove-data  also delete the
polyemesis-data volume` — because in Docker mode the data lives in the
`polyemesis-data` volume, not in a `$DATA_DIR` on the host. **Below, the two
modes differ in what each refusal says and in what `--remove-data` checks, so
read the paragraph for the mode you installed.**

Without `--force` it **refuses while the install is publishing**, in both modes,
but it looks in different places. The systemd script reads the unit's own cgroup
(`/sys/fs/cgroup/system.slice/polyemesis.service/cgroup.procs`) for an FFmpeg
holding an `rtmp:` or `srt:` target, lists the destinations it found, and exits
with `REFUSING: polyemesis is publishing right now (listed above).` — where
`polyemesis` is the service name the installer baked in. The Docker script has
no cgroup to read: it greps the output of `docker compose top` (or
`docker-compose top`, whichever the installer found) for the same FFmpeg
targets, prints up to the first three matching lines, and exits with `REFUSING:
this install is publishing right now (listed above).` Uninstalling ends a live
broadcast, and one that has ended cannot be resumed. Both are scoped on purpose
— to the unit's cgroup, and to the container's own process table — so an
unrelated FFmpeg elsewhere on the box does not block you.

Without `--force` it also **refuses when there is no terminal to ask on**,
printing `No terminal to confirm on. Pass --force if you mean this.` — the same
line in both modes. This is the one that catches Ansible, cron and
`ssh host 'sudo …'`. On a real terminal the two modes ask for different words.
The systemd script asks you to type the service name — `Type the service name
(polyemesis) to confirm: `, and accepts only that name. The Docker script does
not accept the service name at all: it prints `This stops and removes the
container in /opt/polyemesis.` and then `Type "remove" to confirm: `, and takes
only the literal string `remove`. Anything else leaves the host untouched with
`Not confirmed; nothing was changed.` So a non-interactive decommission is:

```bash
sudo /opt/polyemesis/uninstall.sh --force --remove-data
```

**In systemd mode** `--remove-data` is the guarded path, and it is better than
the `rm -rf` you would otherwise write by hand: it refuses an empty, relative or
system directory, and then refuses any directory holding neither `polyemesis.db`
nor `secret.key` — because the path is frozen into the script when the installer
generates it, and an operator who later moved the data directory would otherwise
delete whatever now lives at the old one while the real data survived a
decommission they believed had finished.

**In Docker mode none of that runs.** `--remove-data` there is a bare
`docker volume rm polyemesis-data` with no guard in front of it: no path check,
and no check that the volume is the one this install wrote. It is the flag, not
the script, that decides — so treat it with the care you would give the `rm -rf`
the systemd script exists to avoid.

`secret.key` is what decrypts your stored platform tokens. A backup of the data
directory without it is not a backup you can restore from, and a copy of it is
as sensitive as the tokens themselves. If you are decommissioning a host rather
than reinstalling, remove the data directory too — the uninstall script names
the path.

**Check that backup before you rely on it.** The binary will answer for it:
`-verify-backup <dir>` opens the copy with the same SQLite driver the server
runs on, runs `PRAGMA integrity_check`, reads the schema, and exits. It writes
nothing to the backup and runs no migration — migrating the backup would move
the copy forward to the schema you are keeping a way back *from* — so it is safe
against a backup you intend to keep, and it works on a read-only directory or
mount. It checks a private copy of `polyemesis.db` and its `-wal`, made in the
system temporary directory (`$TMPDIR`, else `/tmp`) and deleted on exit, so that
directory needs free space for one copy of the database.

```bash
/usr/local/bin/polyemesis -verify-backup /var/backups/polyemesis-2026-07-26
```

On success it prints one line:

```text
backup at /var/backups/polyemesis-2026-07-26 opens, passes integrity_check, holds this server's schema and has a secret.key that opens it
```

Anything else is a refusal naming what is wrong: no `polyemesis.db`, a
zero-byte one, one that will not open or fails its integrity check, or — the
quiet one — no `secret.key`, which it calls out separately because that restore
reads as successful right up until go-live, when every destination comes back
disabled. A `secret.key` that is present but wrong is the same restore by a
different door, so it is checked too: read with the parser the server uses at
boot (an empty file, one that is not 64 hex characters, or a directory is
refused), then tried against the credentials the database sealed. For each kind
of sealed value the backup holds, the key must open at least one; a key copied
from another install opens none and is refused, naming the table. It opens the `-wal` sidecar alongside the main file, so a copy taken
from a live database is judged on what it actually holds rather than on a main
file missing the last few minutes.

For a Docker install, unpack the archive and point the image at it:

```bash
docker run --rm -v /var/backups/polyemesis-2026-07-26:/backup:ro \
  rainmanjam/polyemesis -verify-backup /backup
```

The `update.sh` the installer writes runs exactly this check on the backup it
takes, in both modes, and refuses to upgrade if it fails.

### Installs that predate the script

An install done by hand, or one from a version that did not write an
`uninstall.sh` for your mode, leaves the same things behind. Remove them in this
order:

```sh
sudo systemctl disable --now polyemesis
sudo rm -f /etc/systemd/system/polyemesis.service
sudo systemctl daemon-reload          # or systemd still lists a service whose
                                      # binary is gone, and a later `start` fails
sudo rm -f /usr/local/bin/polyemesis
sudo rm -rf /etc/polyemesis
```

and then, only if you mean it:

```sh
sudo rm -rf /var/lib/polyemesis        # database, recordings, secret.key
```

Docker installs additionally keep a named volume, which survives `compose down`
by design:

```sh
docker volume rm polyemesis-data       # same warning applies
```

The firewall rules the installer added are not removed with it. `sudo ufw status`
lists them; delete the ones you no longer want.

---

Configuration reference: [`CONFIGURATION.md`](CONFIGURATION.md), and
`config.example.yaml` for the annotated file itself.
TLS modes and what `auto` resolves to: [`TLS.md`](TLS.md).
Architecture: [`ARCHITECTURE.md`](ARCHITECTURE.md).
Testing without OBS: [`TESTING.md`](TESTING.md).
