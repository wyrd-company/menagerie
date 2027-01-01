# syntax=docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# ---
# relationships:
#   implements: menagerie
# ---
# The Menagerie image: the workspace service (Go, with the web UI embedded)
# and the template service (Rust) under the s6-overlay process supervisor.
# Every build stage runs on the build platform and cross-compiles for the
# target, so only the final stage's package install runs as the target.

ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979

# The web UI. The workspace service embeds its build, so it builds first.
FROM --platform=$BUILDPLATFORM node:26.15.1-trixie-slim@sha256:a74d637856659a6f5bb7e8e815a0c9c0be1901711ae0d0279c1e8a53e8d0c27e AS web
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml ./
RUN npm install --global "$(node -p 'require("./package.json").packageManager')" && pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build && test -f dist/index.html

# The workspace service, the start-up helper that prepares its folders, and
# the workspace-commit client the workspace sockets give each devcontainer,
# static binaries.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS workspace-service
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY backend ./backend
COPY web/embed.go ./web/
COPY docs/specifications/agent-protocol.go docs/specifications/agent-protocol.message.schema.json ./docs/specifications/
COPY --from=web /src/web/dist ./web/dist
# The version that the service tells its controller or its agents.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.builtVersion=$VERSION" -o /out/ ./backend/cmd/menagerie ./backend/cmd/menagerie-folders ./backend/cmd/menagerie-copy ./backend/cmd/workspace-commit

# The template service. curl-sys finds no system libcurl here, so it builds
# curl with rustls into the binary; the binary needs only the C runtime.
FROM --platform=$BUILDPLATFORM rust:1.101.0-slim-trixie@sha256:80ef3a39857119e38e07dec5b547e64e0834a0454a94786fd3b4addf82d18f97 AS template-service
ARG TARGETARCH
ARG BUILDARCH
ENV CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_LINKER=x86_64-linux-gnu-gcc \
    CC_x86_64_unknown_linux_gnu=x86_64-linux-gnu-gcc \
    AR_x86_64_unknown_linux_gnu=x86_64-linux-gnu-ar \
    CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=aarch64-linux-gnu-gcc \
    CC_aarch64_unknown_linux_gnu=aarch64-linux-gnu-gcc \
    AR_aarch64_unknown_linux_gnu=aarch64-linux-gnu-ar
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) target=x86_64-unknown-linux-gnu; cross="gcc-x86-64-linux-gnu libc6-dev-amd64-cross" ;; \
      arm64) target=aarch64-unknown-linux-gnu; cross="gcc-aarch64-linux-gnu libc6-dev-arm64-cross" ;; \
      *) echo "unsupported architecture $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      apt-get update; \
      apt-get install -y --no-install-recommends $cross; \
      rm -rf /var/lib/apt/lists/*; \
    fi; \
    rustup target add "$target"; \
    echo "$target" > /rust-target
WORKDIR /src/template-service
COPY template-service/ ./
# Only the registry is cached: a cached target folder could keep a binary
# built against other system libraries.
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    set -eu; \
    target=$(cat /rust-target); \
    cargo build --locked --release --target "$target"; \
    mkdir -p /out; \
    cp "target/$target/release/menagerie-template-service" /out/; \
    prefix=$(echo "$target" | sed 's/-unknown-/-/'); \
    needed=$("$prefix-readelf" -d /out/menagerie-template-service | sed -n 's/.*Shared library: \[\(.*\)\]/\1/p' | sort | tr '\n' ' '); \
    for library in $needed; do \
      case "$library" in \
        libc.so.6|libm.so.6|libgcc_s.so.1|ld-linux-*) ;; \
        *) echo "the template service links $library; it may link only the C runtime" >&2; exit 1 ;; \
      esac; \
    done; \
    echo "template service links: $needed"

# The binaries alone, for checking a cross-compiled target without
# emulation: docker build --target binaries --output type=local,dest=out .
FROM scratch AS binaries
COPY --from=workspace-service /out/menagerie /out/menagerie-folders /out/menagerie-copy /out/workspace-commit /
COPY --from=template-service /out/menagerie-template-service /

# s6-overlay, downloaded and checked against its release checksums.
FROM --platform=$BUILDPLATFORM $DEBIAN_IMAGE AS s6-overlay
ARG TARGETARCH
# renovate: datasource=github-releases depName=just-containers/s6-overlay versioning=loose extractVersion=^v(?<version>.*)$
ARG S6_OVERLAY_VERSION=3.2.3.2
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=x86_64 ;; \
      arm64) arch=aarch64 ;; \
      *) echo "unsupported architecture $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl xz-utils; \
    rm -rf /var/lib/apt/lists/*; \
    url="https://github.com/just-containers/s6-overlay/releases/download/v${S6_OVERLAY_VERSION}"; \
    mkdir -p /download /s6-overlay; \
    cd /download; \
    for archive in s6-overlay-noarch.tar.xz "s6-overlay-$arch.tar.xz"; do \
      curl -fsSL -o "$archive" "$url/$archive"; \
      curl -fsSL -o "$archive.sha256" "$url/$archive.sha256"; \
      sha256sum -c "$archive.sha256"; \
      tar -xJpf "$archive" -C /s6-overlay; \
    done; \
    test -x /s6-overlay/init

FROM $DEBIAN_IMAGE
ARG VERSION=dev
# git for Toha's file transport, template hooks and initializeCommand; the
# ssh client for Toha's SSH transport through SSH_AUTH_SOCK; curl for the
# health check; rsync for the copy of a workspace that moves.
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl git openssh-client rsync; \
    rm -rf /var/lib/apt/lists/*
COPY --from=s6-overlay /s6-overlay/ /
COPY image/rootfs/ /
# workspace-commit sits beside menagerie, which copies it into each
# workspace's socket folder.
COPY --from=workspace-service /out/menagerie /out/menagerie-folders /out/menagerie-copy /out/workspace-commit /usr/local/bin/
COPY --from=template-service /out/menagerie-template-service /usr/local/bin/menagerie-template-service
# A service that cannot start stops the container. Services report no
# readiness, so s6 starts them in order and never waits on a deadline.
ENV S6_BEHAVIOUR_IF_STAGE2_FAILS=2 \
    S6_CMD_WAIT_FOR_SERVICES_MAXTIME=0
LABEL org.opencontainers.image.title="Menagerie" \
      org.opencontainers.image.description="Manages workspaces and fleets of development containers through a web UI." \
      org.opencontainers.image.source="https://github.com/wyrd-company/menagerie" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="$VERSION"
EXPOSE 8080
HEALTHCHECK CMD ["/usr/local/bin/menagerie-healthcheck"]
ENTRYPOINT ["/init"]
