package httpserver

import (
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/flixermedia/flixer-streamer/internal/token"
	"github.com/gorilla/websocket"
)

var radioIngestUpgrader = websocket.Upgrader{
	ReadBufferSize:  65536,
	WriteBufferSize: 4096,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

func (h *Handler) handleRadioIngest(w http.ResponseWriter, r *http.Request) {
	if h.radio == nil {
		h.writeError(w, http.StatusServiceUnavailable, "radio_unavailable", "Radio streaming is not available")
		return
	}
	rawToken := strings.TrimPrefix(r.URL.Path, "/radio/ingest/")
	if rawToken == "" || strings.Contains(rawToken, "/") {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid ingest token is required")
		return
	}
	claims, err := token.Validate(rawToken, h.secret, time.Now())
	if err != nil || claims.MediaItemID == "" {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid ingest token is required")
		return
	}

	bitrate := 192
	if bStr := r.URL.Query().Get("bitrate"); bStr != "" {
		if parsed, err := strconv.Atoi(bStr); err == nil && parsed >= 96 && parsed <= 320 {
			bitrate = parsed
		}
	}

	wsConn, err := radioIngestUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer wsConn.Close()

	encoderStdin, cleanup, err := h.radio.StartManualIngest(claims.MediaItemID, bitrate)
	if err != nil {
		h.logger.Error("failed to start manual WS ingest", "station", claims.MediaItemID, "error", err)
		return
	}
	defer cleanup()

	cmd := exec.Command(
		h.radio.FFmpegPath(),
		"-hide_banner", "-loglevel", "error",
		"-f", "webm", "-i", "pipe:0",
		"-vn",
		"-f", "s16le", "-acodec", "pcm_s16le", "-ac", "2", "-ar", "44100",
		"pipe:1",
	)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	cmd.Stdout = encoderStdin
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		h.logger.Error("failed to start ffmpeg for WS ingest", "station", claims.MediaItemID, "error", err)
		return
	}
	defer func() {
		_ = stdinPipe.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	h.logger.Info("Flixer DJ WS ingest connected", "station", claims.MediaItemID, "bitrate", bitrate)

	for {
		msgType, data, err := wsConn.ReadMessage()
		if err != nil {
			break
		}
		if msgType == websocket.BinaryMessage && len(data) > 0 {
			if _, wErr := stdinPipe.Write(data); wErr != nil {
				break
			}
		}
	}
}
