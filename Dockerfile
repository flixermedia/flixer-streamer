FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY go.mod go.sum ./
COPY third_party/flixer-logger ./third_party/flixer-logger
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/flixer-streamer ./cmd/flixer-streamer

FROM alpine:3.22 AS runtime
ARG APP_VERSION=dev
RUN apk add --no-cache ca-certificates curl ffmpeg libva mesa-va-gallium \
    && (apk add --no-cache intel-media-driver || true) \
    && addgroup -g 1000 streamer \
    && adduser -D -H -u 1000 -G streamer streamer \
    && mkdir -p /var/cache/flixer/transcode \
    && chown -R streamer:streamer /var/cache/flixer

COPY --from=build /out/flixer-streamer /usr/local/bin/flixer-streamer

ENV APP_VERSION=${APP_VERSION} \
    PORT=8091 \
    FFMPEG_PATH=ffmpeg \
    FFPROBE_PATH=ffprobe \
    TRANSCODE_DIR=/var/cache/flixer/transcode

USER streamer
EXPOSE 8091

HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=5 \
    CMD curl -fsS "http://127.0.0.1:${PORT}/streamer/healthz" >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/flixer-streamer"]
