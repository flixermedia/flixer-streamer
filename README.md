<div align="center">

<img src="https://raw.githubusercontent.com/flixermedia/flixer/main/resources/logo/flixer-logo.png" alt="Flixer logo" width="112" />

# Flixer Streamer

**Secure, efficient playback for your library.**

[Flixer](https://github.com/flixermedia/flixer) · [Documentation](https://docs.flixer.dev) · [Report an issue](https://github.com/flixermedia/flixer-streamer/issues)

</div>

---

> [!WARNING]
> **Under active development.** Flixer components and integration contracts may change. Review release notes before upgrading production installations.

> [!NOTE]
> **Role in Flixer:** Go service for authorized media delivery, FFmpeg remuxing/transcoding, HLS, and trickplay thumbnails. For an end-to-end deployment, start with [Flixer](https://github.com/flixermedia/flixer).

## Features

- **Direct Play & Direct Stream:** HTTP range requests and FFmpeg remuxing to fragmented MP4 or WebM.
- **Transcoding & VOD HLS:** H.264/AAC conversion with height limits and browser compatibility profiles (`mp3`, `vp8`, `vp9`).
- **Protected playback:** Backend-signed JWTs, encrypted media locators, and path-containment checks.
- **IPTV live HLS:** Refreshable playlists and proxied segments restricted to public upstream addresses.
- **Trickplay & sidecars:** Serves indexed trickplay HLS playlists (with Jellyscrub BIF fallback), subtitles, and lyrics.

## Getting started

### Run from source

Requires Go 1.25+, FFmpeg, and FFprobe:

```bash
git clone https://github.com/flixermedia/flixer-streamer.git
cd flixer-streamer
cp .env.example .env
# Configure APP_SECRET and FLIXER_URL
go build -o flixer-streamer ./cmd/flixer-streamer
./flixer-streamer
```

Verify liveness with `curl http://localhost:8091/streamer/healthz`. For containers, run `docker build -t flixer-streamer:local .`.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8091` | HTTP listen port. |
| `APP_SECRET` | unset | Shared backend signing secret (at least 32 random bytes). |
| `FLIXER_URL` | unset | Core Flixer API URL for trusted media root discovery. |
| `FFMPEG_PATH` / `FFPROBE_PATH` | system `PATH` | Media executables. |
| `MAX_TRANSCODES` | `0` | Concurrent FFmpeg limit (`0` = unlimited). |
| `TRICKPLAY_DIR` | unset | Shared thumbnail cache directory from the indexer. |
| `ALLOWED_ORIGINS` | unset | Browser CORS allowlist. |

See [`.env.example`](.env.example) for all options.

## Endpoints

| Route | Function |
| --- | --- |
| `GET /streamer/healthz` | Service liveness check. |
| `GET /streamer/info/{token}` | Playback metadata. |
| `GET, HEAD /streamer/stream/{token}` | Authorized media delivery (`height`, `start`, `audioTrack`, `compat`). |
| `GET, HEAD /streamer/hls/{token}/...` | Authorized VOD HLS playlist and segments. |
| `GET /streamer/live/{token}` | Authorized IPTV live HLS playlist. |
| `GET /streamer/live/{token}/resource/{id}` | Proxied live HLS resource. |
| `GET /streamer/lyrics/{token}` | Sidecar lyrics. |
| `GET /streamer/subtitles/{token}` | Sidecar subtitle listing or file. |
| `GET, HEAD /streamer/trickplay/{token}/tiles.m3u8` | Trickplay HLS image playlist (plus legacy `index.json` / `{tile}.jpg`). |
| `GET, DELETE /streamer/admin/sessions` | List or cancel active sessions (requires admin bearer key). |

See [`DESIGN.md`](DESIGN.md) for architecture and protocol details. Keep this service behind your trusted reverse proxy with HTTPS enabled.

## Ecosystem

Part of the [Flixer](https://github.com/flixermedia/flixer) platform. See the [ecosystem guide](https://docs.flixer.dev/ecosystem) for all services.

## Contributing

Bug reports, pull requests, and documentation improvements are welcome. Open an [issue](https://github.com/flixermedia/flixer-streamer/issues) or submit a pull request.

## Licence

Check the applicable licence for this component before redistributing it.

---

<div align="center">

**Your media. Your server. Your rules.**

</div>
