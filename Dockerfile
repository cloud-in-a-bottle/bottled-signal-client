FROM docker.io/library/golang:1.27-trixie AS build

WORKDIR /src
# The module and build caches persist between builds on the same host (podman keeps cache mounts), so a change to
# this app's code only recompiles its own packages, not mautrix and cgo sqlite.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ cmd/
COPY internal/ internal/
# cgo for sqlite (mattn/go-sqlite3); sqlite_fts5 for message search.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -tags sqlite_fts5 -trimpath -ldflags "-s -w" -o /out/bottled-signal-client ./cmd/bottled-signal-client

FROM docker.io/library/debian:trixie-slim

# signal-cli's native (GraalVM) build, from cloud-in-a-bottle's fork (its FORK.md lists the changes): a single binary
# needing only glibc >= 2.34 and zlib. SIGNAL_CLI_RELEASE is the fork's release tag, SIGNAL_CLI_VERSION upstream's
# version it's built on.
ARG SIGNAL_CLI_RELEASE=v0.14.11-bottled.2
ARG SIGNAL_CLI_VERSION=0.14.11
ARG SIGNAL_CLI_SHA256_AMD64=447c3020ec93ccef4269b64b14df9450e301bec15ac88816c04741778dc342ca
ARG SIGNAL_CLI_SHA256_ARM64=f4c3c5479e11447e450d37de062df61f3829a606d342408ed8bff6f7eed3f079
RUN case "$(dpkg --print-architecture)" in \
        amd64) suffix="" sha256="$SIGNAL_CLI_SHA256_AMD64" ;; \
        arm64) suffix="-aarch64" sha256="$SIGNAL_CLI_SHA256_ARM64" ;; \
        *) echo "no signal-cli build for $(dpkg --print-architecture)" >&2; exit 1 ;; \
    esac \
    && apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata curl \
    && curl -fsSL -o /tmp/signal-cli.tar.gz \
        "https://github.com/cloud-in-a-bottle/signal-cli/releases/download/${SIGNAL_CLI_RELEASE}/signal-cli-${SIGNAL_CLI_VERSION}-Linux-native${suffix}.tar.gz" \
    && echo "${sha256}  /tmp/signal-cli.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/signal-cli.tar.gz -C /usr/local/bin signal-cli \
    && rm /tmp/signal-cli.tar.gz \
    && apt-get purge -y curl && apt-get autoremove -y \
    && rm -rf /var/lib/apt/lists/*
ENV SIGNAL_CLI_BIN=/usr/local/bin/signal-cli
COPY --from=build /out/bottled-signal-client /usr/local/bin/bottled-signal-client

EXPOSE 8080

CMD ["bottled-signal-client"]
