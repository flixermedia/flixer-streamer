#!/usr/bin/env bash
# Builds flixer-streamer_<version>_<arch>.deb.
# Usage: ./deploy/deb/build-deb.sh <version> <amd64|arm64> [output_dir]
set -euo pipefail

VERSION="${1:?Usage: $0 <version> <amd64|arm64> [output_dir]}"
ARCH="${2:?Usage: $0 <version> <amd64|arm64> [output_dir]}"
OUT_DIR="${3:-dist-deb}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

PKG_DIR="$STAGE/flixer-streamer_${VERSION}_${ARCH}"
mkdir -p "$PKG_DIR/DEBIAN" "$PKG_DIR/usr/local/bin" "$PKG_DIR/lib/systemd/system" "$PKG_DIR/var/cache/flixer/transcode"

(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -ldflags="-s -w" -o "$PKG_DIR/usr/local/bin/flixer-streamer" ./cmd/flixer-streamer)
chmod 0755 "$PKG_DIR/usr/local/bin/flixer-streamer"

cat <<EOF >"$PKG_DIR/lib/systemd/system/flixer-streamer.service"
[Unit]
Description=Flixer Media Streamer & Transcoder
After=network.target flixer-secrets.service flixer-logger.service flixer-api.service
Wants=flixer-secrets.service flixer-logger.service flixer-api.service

[Service]
Type=simple
User=flixer
Group=flixer
Environment=PORT=8091
Environment=APP_VERSION=${VERSION}
Environment=FFMPEG_PATH=ffmpeg
Environment=FFPROBE_PATH=ffprobe
Environment=TRANSCODE_DIR=/var/cache/flixer/transcode
Environment=TRICKPLAY_DIR=/var/lib/flixer/cache/trickplay
EnvironmentFile=-/etc/flixer/flixer.env
ExecStart=/usr/local/bin/flixer-streamer
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

cat <<EOF >"$PKG_DIR/DEBIAN/control"
Package: flixer-streamer
Version: ${VERSION}
Section: video
Priority: optional
Architecture: ${ARCH}
Maintainer: Flixer Media <hello@flixer.dev>
Depends: ffmpeg, ca-certificates
Description: Flixer media streaming and transcoding service
EOF

cat <<'EOF' >"$PKG_DIR/DEBIAN/postinst"
#!/bin/sh
set -e
if ! getent group flixer >/dev/null 2>&1; then groupadd --system flixer; fi
if ! getent passwd flixer >/dev/null 2>&1; then useradd --system --gid flixer --home-dir /var/lib/flixer --shell /usr/sbin/nologin flixer; fi
for grp in video render; do
  if getent group "$grp" >/dev/null 2>&1; then usermod -aG "$grp" flixer || true; fi
done
chown -R flixer:flixer /var/cache/flixer
systemctl daemon-reload || true
EOF
chmod 0755 "$PKG_DIR/DEBIAN/postinst"

mkdir -p "$OUT_DIR"
dpkg-deb --build --root-owner-group "$PKG_DIR" "$OUT_DIR/flixer-streamer_${VERSION}_${ARCH}.deb"
