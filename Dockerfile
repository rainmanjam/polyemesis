# polyemesis — optional container image.
#
# Docker is never required: `make build` produces a self-contained binary that
# runs on any host with FFmpeg installed. This image exists for people who
# prefer containers, and it bundles FFmpeg so there is nothing else to install.
#
# Alpine rather than distroless, deliberately: polyemesis shells out to ffmpeg
# and ffprobe, so the image needs a real FFmpeg with SRT support. Alpine's
# ffmpeg package is built with libsrt; distroless has no package manager and
# would mean vendoring an FFmpeg build by hand.
#
# See docs/INSTALL.md for the per-platform install guide this image is one of.
#
# This image has NO hardware encoding. Alpine's ffmpeg carries the VA-API and
# NVENC wrappers, but the vendor runtimes they dlopen() at startup are not here
# and are not installable from the host by passing a device in — so every
# rendition on this image software-encodes, which will not hold 4K60. For a GPU,
# build Dockerfile.cuda (NVIDIA) or Dockerfile.vaapi (Intel/AMD) instead, and
# read docs/HARDWARE.md first: the passthrough flags are the part that goes
# wrong.

# ---------- stage 1: build the web UI ----------
# Vite 8 requires Node ^20.19 || >=22.12; the 24 line satisfies that and keeps
# satisfying it as it moves. Keep this in step with ui/package.json's
# @types/node major: typing against a newer Node than the one that runs the
# build is how you get code that compiles here and throws at runtime.
#
# --platform=$BUILDPLATFORM pins this stage to the machine doing the building,
# never the target architecture. The output is JavaScript and CSS, which are
# architecture-independent, so emulating this stage under QEMU for an arm64
# target would burn minutes to produce identical bytes.
FROM --platform=$BUILDPLATFORM node:24-alpine@sha256:8a32c8cf649a49915a66e81e7a609223c708d0adabf288ee3f4077d765542f85 AS ui
WORKDIR /src/ui
# Copy manifests first so a dependency-only change reuses the install layer.
COPY ui/package.json ui/package-lock.json* ./
RUN npm ci --ignore-scripts
COPY ui/ ./
# The Vite config writes to ../internal/web/dist, so that path must exist.
RUN mkdir -p /src/internal/web && npm run build

# ---------- stage 2: build the Go binary ----------
# This tag must be >= the `go` directive in go.mod. The official golang images
# set GOTOOLCHAIN=local, so a too-old image does not quietly download a newer
# toolchain the way a developer's machine does — it fails the build outright
# with "go.mod requires go >= …". Bump this line whenever go.mod's floor moves.
# Also pinned to $BUILDPLATFORM, and then cross-compiled with GOARCH below.
# The alternative — running the Go toolchain under QEMU for the target arch —
# is both far slower and unreliable: `go mod download` fetching from
# proxy.golang.org through emulation times out its TLS handshake often enough
# to fail a multi-arch build outright, which is exactly what it did here.
#
# Cross-compiling is safe because CGO_ENABLED=0 already: there is no C
# toolchain in the picture, so a native Go compiler targeting another GOARCH
# produces the same static binary emulation would have.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Bring in the compiled UI so go:embed picks it up rather than the placeholder.
COPY --from=ui /src/internal/web/dist ./internal/web/dist
ARG VERSION=docker
# Supplied automatically by buildx, and defaulted so a plain `docker build`
# with no buildx still works.
ARG TARGETOS=linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/polyemesis ./cmd/polyemesis

# ---------- stage 3: runtime ----------
#
# Alpine 3.24, which ships FFmpeg 8.1.3.
#
# This image sat on 3.22/FFmpeg 6.1.x for a while on the theory that 6.1 was
# "the series this project is exercised against". That had it backwards. The
# six host acceptance suites — 156 checks covering multitrack routing, the
# loudness analyser, ducking, denoise, delay, the rendition ladder and the
# encoder probes — run against whatever FFmpeg is on the developer machine,
# and that has been 8.1.2. The 6.1.x container was the LESS tested
# configuration, not the more tested one, and pinning to it meant shipping
# something no suite had ever exercised end to end.
#
# EVERY FROM IN THIS FILE IS tag@digest (checked 2026-09-23, the multi-arch
# index digest, so amd64 and arm64 both resolve through it). The tag used to
# float, so rebuilds picked up musl/openssl fixes on their own -- and two builds
# of one commit could start from different bytes, with whatever the registry
# served that day going into a release unreviewed. The fixes now arrive as a
# dependabot PR (.github/dependabot.yml, docker ecosystem): it reads the tag to
# know what to track and proposes the new digest, weekly. Keep the tag when you
# bump by hand; a bare @sha256 gives dependabot nothing to track.
# internal/testenv/dockerfile_digest_pin_test.go fails a FROM without a digest.
# To find the current digest:
#   docker buildx imagetools inspect alpine:3.24 --format '{{json .Manifest}}' | jq -r .digest
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

ARG VERSION=dev

# OCI labels, on the image itself rather than only in the workflow.
#
# The workflow's metadata-action injects these for the default image, but a
# label baked into the Dockerfile survives a `docker build` run by hand -- which
# is how the GPU images are built by anyone with the hardware to test them, and
# how this image is built by anyone auditing it. A registry listing with no
# description, source or licence is one people scroll past.
LABEL org.opencontainers.image.title="polyemesis" \
      org.opencontainers.image.description="Self-hosted restreaming with per-destination audio routing. One ingest, many platforms, a different audio mix for each." \
      org.opencontainers.image.url="https://github.com/rainmanjam/polyemesis" \
      org.opencontainers.image.source="https://github.com/rainmanjam/polyemesis" \
      org.opencontainers.image.documentation="https://github.com/rainmanjam/polyemesis/tree/main/docs" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.vendor="polyemesis" \
      org.opencontainers.image.version="${VERSION}"


# FFMPEG_VERSION is pinned, not floating, because `apk add ffmpeg` resolves to
# whatever the branch happens to hold on the day you build. That makes an image
# rebuilt six months from now a different product with the same tag — and the
# thing that drifts is the transcoder, where a behaviour change shows up as a
# broken stream rather than a build error.
#
# Pinned means a rebuild FAILS LOUDLY once Alpine republishes ffmpeg at a new
# version or -r revision, since the branch index only carries the current one.
# That failure is the feature: it is the prompt to bump this on purpose. It is
# also the failure that took every image build down when 3.24 moved from
# 8.1.2-r0 to 8.1.3-r0 (2026-10), and apk's own words for it -- "unable to
# select packages" -- did not say what to do. So the RUN below catches it and
# prints what the branch holds now. To bump:
#
#   1. docker run --rm alpine:3.24 sh -c 'apk update >/dev/null && apk list ffmpeg'
#      (or https://pkgs.alpinelinux.org/packages?name=ffmpeg&branch=v3.24)
#   2. Set FFMPEG_VERSION to what it prints, matching on BOTH amd64 and arm64.
#   3. Confirm the new build still has SRT before shipping it:
#      docker run --rm <image> ffmpeg -protocols | tr ' ' '\n' | grep -x srt
#
# 8.1.4-r0 is what v3.24/community serves for linux/amd64 and linux/arm64
# (checked 2026-12-09, after 3.24 dropped 8.1.3-r0 and the scheduled release
# build of 2026-12-08 failed on it).
#
# WHY NOT 9.x HERE YET. Alpine 3.25 packages 9.1-r0 (checked 2026-12-09), so
# the 9.x move is now the FROM line plus this pin; it is taken on its own in
# the alpine 3.25 pull request (#1161), not folded into a pin fix. The history
# of why it waited for a stable branch, measured 2026-10-29 when 9.0.2-r0
# existed only in edge:
#   - `apk add --repository=.../edge/community ffmpeg=9.0.2-r0` on this base
#     FAILS: edge's ffmpeg links libx265.so.216, libvpx.so.12 and
#     libbluray.so.4, which 3.24 does not have.
#   - Adding edge/main as well installs, but 104 of the 107 packages come from
#     edge (libstdc++, libgcc, x264, x265, libsrt, libva, glib ...) on top of
#     3.24's musl and openssl: a userland Alpine does not build or support,
#     and one that changes under the same tag whenever edge moves.
#   - An alpine:edge base works and keeps VAAPI, but is a rolling distribution
#     under a release image.
# So the move waited for a stable branch (3.25) to package 9.x. FFmpeg 9.0.0
# and 9.0.1 must never be taken: both carry a scheduler change (reverted in 9.0.2 by
# FFmpeg commit 9d4ca2122) that misorders output and stops streams early. See
# docs/investigations/ffmpeg-9-upgrade-risk.md.
#
# The trailing grep is not decoration: it fails the build rather than shipping
# an image whose multitrack SRT ingest cannot work. `grep srt` would be no check
# at all — every build lists `srtp`, which is a different protocol.
ARG FFMPEG_VERSION=8.1.4-r0
# CAPTION FONTS. Burned captions on a vertical short are drawn by libass, which
# picks fonts through fontconfig: the bundled Inter first (the server points
# libass at its fonts directory), then any INSTALLED font for a glyph Inter
# lacks. Alpine installs no font at all, so without one a Hebrew or Arabic
# caption draws as boxes. DejaVu (about 10 MiB) covers Arabic, Hebrew and
# monochrome symbols, and was MEASURED to render them shaped: font-noto's core
# package was tried first and is worse, because its Noto Sans Math claims the
# Arabic code points to fontconfig and then draws them as boxes. Colour emoji
# fonts are not used at all -- libass draws outline glyphs only. CJK is 88 MiB
# and left out of the default; add it with
#   docker build --build-arg CAPTION_FONTS="fontconfig font-dejavu font-noto-cjk" .
# or drop a .ttf/.otf into <data>/fonts. An empty value builds an image with no
# fallback fonts, whose captions are Latin, Greek and Cyrillic only.
ARG CAPTION_FONTS="fontconfig font-dejavu"
RUN if ! apk add --no-cache ca-certificates "ffmpeg=${FFMPEG_VERSION}" tzdata ${CAPTION_FONTS}; then \
      echo "FFMPEG_VERSION=${FFMPEG_VERSION} is not in this Alpine branch any more." >&2; \
      echo "It now serves:" >&2; \
      apk --no-cache policy ffmpeg >&2 || true; \
      echo "Set ARG FFMPEG_VERSION in the Dockerfile to that version (see the comment above it)," \
           "or pass --build-arg FFMPEG_VERSION=<it>." >&2; \
      exit 1; \
    fi \
 && adduser -D -u 10001 polyemesis \
 && { ffmpeg -hide_banner -protocols | tr ' ' '\n' | grep -qx srt \
      || { echo "ffmpeg ${FFMPEG_VERSION} was built without SRT; refusing to ship it" >&2; exit 1; }; }
COPY --from=build /out/polyemesis /usr/local/bin/polyemesis

# The data directory holds the database, the secret key and recordings.
# Mount a volume here or everything is lost when the container is replaced.
# 0750, not the default 0755: /data holds polyemesis.db, which carries every
# destination stream key in plaintext. See issue #297.
RUN mkdir -p /data && chown polyemesis:polyemesis /data && chmod 0750 /data
VOLUME ["/data"]
USER polyemesis
WORKDIR /data

EXPOSE 8080/tcp
# SRT is UDP. Forgetting the /udp suffix is the classic reason an SRT ingest
# silently never receives anything.
EXPOSE 6000/udp
EXPOSE 1935/tcp
# Only needed for `tls.mode: acme` (and for `auto` when it resolves to acme).
# Let's Encrypt validates over HTTP-01, which means it must reach
# http://<hostname>/.well-known/acme-challenge/… on port 80 from the public
# internet — so the port has to be published on the host too, not merely
# declared here. Every other TLS mode leaves this unused: polyemesis still binds
# it for the HTTP->HTTPS redirect when it terminates TLS, but a failure to bind
# is a warning, not a fatal error.
EXPOSE 80/tcp

# The health endpoint is unauthenticated precisely so this works. It speaks
# plain HTTP: if you turn on TLS *inside* the container rather than at a proxy
# in front of it, change this to `wget --no-check-certificate -qO- https://…`
# or the container will be reported unhealthy while serving perfectly well.
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s \
  CMD wget -qO- http://127.0.0.1:8080/api/v1/health || exit 1

ENTRYPOINT ["polyemesis"]
CMD ["-addr", ":8080", "-data", "/data"]
