FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY go.mod go.sum ./
COPY third_party/flixer-logger ./third_party/flixer-logger
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/flixer-streamer ./cmd/flixer-streamer

FROM debian:bookworm-slim AS runtime
ARG APP_VERSION=dev
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        gnupg \
    && mkdir -p /etc/apt/keyrings \
    && curl -fsSL https://repo.jellyfin.org/jellyfin_team.gpg.key | gpg --dearmor -o /etc/apt/keyrings/jellyfin.gpg \
    && echo "deb [signed-by=/etc/apt/keyrings/jellyfin.gpg] https://repo.jellyfin.org/debian bookworm main" > /etc/apt/sources.list.d/jellyfin.list \
    && apt-get update && apt-get install -y --no-install-recommends \
        jellyfin-ffmpeg7 \
    && ln -sf /usr/lib/jellyfin-ffmpeg/ffmpeg /usr/local/bin/ffmpeg \
    && ln -sf /usr/lib/jellyfin-ffmpeg/ffprobe /usr/local/bin/ffprobe \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 streamer \
    && useradd --uid 1000 --gid 1000 --no-create-home --shell /usr/sbin/nologin streamer \
    && mkdir -p /var/cache/flixer/transcode \
    && chown -R streamer:streamer /var/cache/flixer

COPY --from=build /out/flixer-streamer /usr/local/bin/flixer-streamer

ENV APP_VERSION=${APP_VERSION} \
    PORT=8091 \
    FFMPEG_PATH=/usr/lib/jellyfin-ffmpeg/ffmpeg \
    FFPROBE_PATH=/usr/lib/jellyfin-ffmpeg/ffprobe \
    TRANSCODE_DIR=/var/cache/flixer/transcode

USER streamer
EXPOSE 8091

HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=5 \
    CMD curl -fsS "http://127.0.0.1:${PORT}/streamer/healthz" >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/flixer-streamer"]
