# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags='-s -w' -o /out/kiroacp .

FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS cli
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl unzip \
    && rm -rf /var/lib/apt/lists/*
ARG TARGETARCH
# Version and checksums from https://prod.download.cli.kiro.dev/stable/latest/manifest.json
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=x86_64; sha=71ff4460f103fc482eb5e4a44906e8355b95b3ce6594f26e62f1c93744360c40 ;; \
      arm64) arch=aarch64; sha=e13f4ccd2465034688186ef92f06ff12779227a557e1cd18a8229f3d75f34d4b ;; \
      *) echo "Unsupported Kiro CLI architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL --retry 3 "https://prod.download.cli.kiro.dev/stable/3.14.0/kirocli-${arch}-linux.zip" -o /tmp/cli.zip; \
    printf '%s  %s\n' "$sha" /tmp/cli.zip | sha256sum -c -; \
    unzip -j /tmp/cli.zip kirocli/bin/kiro-cli -d /out; \
    chmod 0755 /out/kiro-cli

FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl libgcc-s1 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --uid 10001 --shell /bin/bash kiro \
    && install -d -m 0700 -o kiro -g kiro /home/kiro/.kiro /home/kiro/.kiro/settings
COPY --from=cli /out/kiro-cli /usr/local/bin/kiro-cli
COPY --from=build /out/kiroacp /usr/local/bin/kiroacp
COPY deploy/permissions.yaml /home/kiro/.kiro/settings/permissions.yaml
ENV HOME=/home/kiro LISTEN_ADDR=:8080
WORKDIR /home/kiro
USER kiro
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD curl -fsS http://127.0.0.1:8080/healthz || exit 1
CMD ["kiroacp"]
