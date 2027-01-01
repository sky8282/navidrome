FROM --platform=$BUILDPLATFORM ghcr.io/crazy-max/osxcross:14.5-debian AS osxcross

########################################################################################################################
### Build xx (original image: tonistiigi/xx)
FROM --platform=$BUILDPLATFORM alpine:3.22 AS xx-build

# v1.9.0
ENV XX_VERSION=a5592eab7a57895e8d385394ff12241bc65ecd50

RUN apk add -U --no-cache git
RUN git clone https://github.com/tonistiigi/xx && \
    cd xx && \
    git checkout ${XX_VERSION} && \
    mkdir -p /out && \
    cp src/xx-* /out/

RUN cd /out && \
    ln -s xx-cc /out/xx-clang && \
    ln -s xx-cc /out/xx-clang++ && \
    ln -s xx-cc /out/xx-c++ && \
    ln -s xx-apt /out/xx-apt-get

# xx mimics the original tonistiigi/xx image
FROM scratch AS xx
COPY --from=xx-build /out/ /usr/bin/

########################################################################################################################
### Build Navidrome UI
FROM --platform=$BUILDPLATFORM node:lts-alpine AS ui
WORKDIR /app

# Install node dependencies
COPY ui/package.json ui/package-lock.json ./
COPY ui/bin/ ./bin/
RUN npm ci

# Build bundle
COPY ui/ ./
RUN npm run build -- --outDir=/build

FROM scratch AS ui-bundle
COPY --from=ui /build /build

FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS build-debian
COPY --from=xx / /

ARG TARGETPLATFORM

RUN apt-get update && apt-get install -y --no-install-recommends clang lld file git
RUN xx-apt install -y binutils gcc g++ libc6-dev zlib1g-dev
RUN xx-verify --setup

WORKDIR /workspace

RUN --mount=type=bind,source=. \
    --mount=type=cache,target=/root/.cache \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download

ARG GIT_SHA
ARG GIT_TAG

RUN --mount=type=bind,source=. \
    --mount=from=ui,source=/build,target=./ui/build,ro \
    --mount=type=cache,target=/root/.cache \
    --mount=type=cache,target=/go/pkg/mod <<EOT
    set -e
    xx-go --wrap
    export CGO_ENABLED=1
    export CC=$(xx-info)-gcc
    export CXX=$(xx-info)-g++
    BUILD_TAGS=$(./release/build-tags.sh)
    go build -tags="${BUILD_TAGS}" -ldflags="-w -s \
        -linkmode=external -extldflags '-latomic' \
        -X github.com/navidrome/navidrome/consts.gitSha=${GIT_SHA} \
        -X github.com/navidrome/navidrome/consts.gitTag=${GIT_TAG}" \
        -o /out/navidrome .
    ./release/verify-binary.sh /out/navidrome
    xx-verify /out/navidrome
    file /out/navidrome | grep -q "dynamically linked" || { echo "ERROR: /out/navidrome is not dynamically linked"; file /out/navidrome; exit 1; }
EOT

########################################################################################################################
### Build Navidrome binary for standalone distribution (static glibc, cross-compiled)
FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS base
RUN apt-get update && apt-get install -y clang lld
COPY --from=xx / /
WORKDIR /workspace

FROM --platform=$BUILDPLATFORM base AS build

# Install build dependencies for the target platform
ARG TARGETPLATFORM

RUN xx-apt install -y binutils gcc g++ libc6-dev zlib1g-dev
RUN xx-verify --setup

# xx has no FreeBSD toolchain. Zig bundles the FreeBSD headers and libc stubs.
RUN <<EOT
    set -e
    [ "$(xx-info os)" = "freebsd" ] || exit 0
    apt-get install -y --no-install-recommends python3-pip
    pip install --break-system-packages ziglang==0.17.1
EOT

RUN --mount=type=bind,source=. \
    --mount=type=cache,target=/root/.cache \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download

ARG GIT_SHA
ARG GIT_TAG

RUN --mount=type=bind,source=. \
    --mount=from=ui,source=/build,target=./ui/build,ro \
    --mount=from=osxcross,src=/osxcross/SDK,target=/xx-sdk,ro \
    --mount=type=cache,target=/root/.cache \
    --mount=type=cache,target=/go/pkg/mod <<EOT
    set -e

    # Setup CGO cross-compilation environment
    xx-go --wrap
    export CGO_ENABLED=1
    cat "$(go env GOENV)" 2>/dev/null || true

    # Darwin (macOS) requires clang (default) and Windows requires gcc. Every other xx target can use any compiler.
    if [ "$(xx-info os)" = "freebsd" ]; then
        export CC="python3 -m ziglang cc -target $(xx-info march)-freebsd.14.0"
        # Go passes -g to the linker after -s, and zig obeys the last one.
        export LD_EXTRA="-extldflags '-s'"
    elif [ "$(xx-info os)" != "darwin" ]; then
        export CC=$(xx-info)-gcc
        export CXX=$(xx-info)-g++
        export LD_EXTRA="-extldflags '-static -latomic'"
    fi
    # GNU ld corrupts the R_ARM_IRELATIVE addends of libatomic's ifunc resolvers
    # (wrong address, Thumb bit lost) once .text outgrows the 16MB Thumb branch
    # range, making static arm binaries jump to garbage inside glibc's ifunc
    # resolution and crash before main() (issue #5738). Link 32-bit arm with LLD,
    # which emits correct addends.
    if [ "$(xx-info arch)" = "arm" ]; then
        export LD_EXTRA="-extldflags '-static -latomic -fuse-ld=lld'"
    fi
    if [ "$(xx-info os)" = "windows" ]; then
        export EXT=".exe"
    fi

    BUILD_TAGS=$(./release/build-tags.sh)
    go build -tags="${BUILD_TAGS}" -ldflags="${LD_EXTRA} -w -s \
        -X github.com/navidrome/navidrome/consts.gitSha=${GIT_SHA} \
        -X github.com/navidrome/navidrome/consts.gitTag=${GIT_TAG}" \
        -o /out/navidrome${EXT} .
    # Zig leaves the ELF OS ABI as SYSV, but FreeBSD's own binaries (and xx-verify) expect it to be set.
    if [ "$(xx-info os)" = "freebsd" ]; then
        elfedit --output-osabi=FreeBSD /out/navidrome
    fi
    # Fail the build if native libwebp (purego) leaked into a 32-bit binary (issue #5738).
    ./release/verify-binary.sh /out/navidrome*
EOT

# Verify if the binary was built for the correct platform and it is statically linked (Zig has no static FreeBSD libc)
RUN xx-verify $([ "$(xx-info os)" = "freebsd" ] || echo --static) /out/navidrome*

FROM scratch AS binary
COPY --from=build /out /

FROM --platform=$BUILDPLATFORM debian:trixie-slim AS mpv-openjoc
ARG TARGETARCH
ARG MPV_REPO=sky8282/mpv-openJOC
ARG MPV_VERSION=latest

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    && rm -rf /var/lib/apt/lists/*

RUN set -eux; \
    mkdir -p /out/hrtf; \
    ARCH="${TARGETARCH:-amd64}"; \
    case "${ARCH}" in \
      amd64) MPV_ASSET="mpv-linux-x64.tar.gz" ;; \
      arm64) MPV_ASSET="mpv-linux-arm64.tar.gz" ;; \
      *) echo "unsupported arch: ${ARCH}" >&2; exit 1 ;; \
    esac; \
    if [ "${MPV_VERSION}" = "latest" ]; then \
      ASSET_URL="https://github.com/${MPV_REPO}/releases/latest/download/${MPV_ASSET}"; \
    else \
      ASSET_URL="https://github.com/${MPV_REPO}/releases/download/${MPV_VERSION}/${MPV_ASSET}"; \
    fi; \
    TMPDIR="$(mktemp -d)"; \
    mkdir -p "${TMPDIR}/ext"; \
    curl -fsSL -o "${TMPDIR}/${MPV_ASSET}" "${ASSET_URL}"; \
    tar -xzf "${TMPDIR}/${MPV_ASSET}" -C "${TMPDIR}/ext"; \
    MPV_BIN="$(find "${TMPDIR}/ext" -type f -name 'mpv' | head -n 1 || true)"; \
    if [ -z "${MPV_BIN}" ]; then \
      echo "mpv binary not found in ${MPV_ASSET}" >&2; \
      find "${TMPDIR}/ext" -maxdepth 3 >&2; \
      exit 1; \
    fi; \
    install -m 0755 "${MPV_BIN}" /out/mpv; \
    HRTF_DIR="$(find "${TMPDIR}/ext" -type d -name 'hrtf' | head -n 1 || true)"; \
    if [ -n "${HRTF_DIR}" ]; then \
      cp -a "${HRTF_DIR}/." /out/hrtf/; \
    fi; \
    find "${TMPDIR}/ext" -type f \( -name '*.jochrtf' -o -name '*.sofa' \) -not -path '*/hrtf/*' -exec cp -f {} /out/hrtf/ \; ; \
    rm -rf "${TMPDIR}"

FROM debian:trixie-slim AS final
LABEL maintainer="deluan@navidrome.org"
LABEL org.opencontainers.image.source="https://github.com/sky8282/navidrome"

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    ffmpeg \
    libatomic1 \
    libwebp7 \
    libwebpdemux2 \
    libwebpmux3 \
    sqlite3 \
    tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /usr/local/bin/hrtf \
    && for lib in libwebp libwebpdemux libwebpmux; do \
        target=$(ls /usr/lib/*-linux-gnu/${lib}.so.* 2>/dev/null | head -1) && \
        [ -n "$target" ] && ln -sf "$target" "$(dirname "$target")/${lib}.so"; \
    done

COPY --from=mpv-openjoc /out/mpv /usr/local/bin/mpv
COPY --from=mpv-openjoc /out/hrtf/ /usr/local/bin/hrtf/

RUN chmod 0755 /usr/local/bin/mpv \
    && (/usr/local/bin/mpv --no-video --ao=null --version >/dev/null || { echo "=== arch: $(uname -m) ==="; ldd /usr/local/bin/mpv || true; exit 1; }) \
    && /usr/local/bin/mpv --list-options | grep -q 'ad-ac4-output' \
    && /usr/local/bin/mpv --list-options | grep -q 'ad-joc'

COPY --from=build-debian /out/navidrome /app/
COPY release/docker/navidrome.toml /app/navidrome.toml.default

# Auto-copy default config to ND_CONFIGFILE on first start if missing
RUN <<'EOT'
cat > /app/entrypoint.sh <<'SCRIPT'
#!/bin/sh
set -e

CONFIG_FILE="${ND_CONFIGFILE:-/data/navidrome.toml}"
mkdir -p "$(dirname "$CONFIG_FILE")" 2>/dev/null || true

if [ ! -f "$CONFIG_FILE" ] && [ -f /app/navidrome.toml.default ]; then
    cp /app/navidrome.toml.default "$CONFIG_FILE" 2>/dev/null || \
        echo "Warning: unable to copy default config to $CONFIG_FILE (check directory permissions)"
fi

exec /app/navidrome "$@"
SCRIPT
chmod +x /app/entrypoint.sh
EOT

VOLUME ["/data", "/music"]
ENV ND_MUSICFOLDER=/music
ENV ND_DATAFOLDER=/data
ENV ND_CONFIGFILE=/data/navidrome.toml
ENV ND_PORT=4533
ENV ND_TRANSCODING_SPATIALENABLED=true
ENV ND_TRANSCODING_SPATIALOUTPUT=binaural
ENV ND_TRANSCODING_SPATIALENGINE=auto
ENV ND_TRANSCODING_SPATIALMODE=mid
ENV ND_TRANSCODING_SPATIALHRTF=/usr/local/bin/hrtf/D2.jochrtf
ENV ND_TRANSCODING_SPATIALDIALOGUEENHANCEMENT=0
ENV ND_TRANSCODING_SPATIALWORKERS=1
ENV ND_TRANSCODING_SPATIALMPVARGS="--ad-joc-output=binaural,--ad-joc-engine=legacy,--ad-joc-head-track=fixed,--ad-joc-gain-db=6,--ad-joc-rotate-dps=-30,--ad-ac4-output=binaural,--ad-ac4-engine=legacy,--ad-ac4-head-track=fixed,--ad-ac4-gain-db=6,--ad-ac4-rotate-dps=-30"
RUN touch /.nddockerenv

EXPOSE ${ND_PORT}
WORKDIR /app
ENV PATH="/app:${PATH}"

ENTRYPOINT ["/app/entrypoint.sh"]