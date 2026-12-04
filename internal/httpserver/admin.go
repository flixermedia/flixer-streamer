package httpserver

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flixermedia/flixer-streamer/internal/transcode"
)

// AdminKey derives the bearer key for the /admin endpoints from the shared
// stream secret, so Flixer needs no extra configuration. These endpoints are
// not exposed by the reverse proxy; only the Flixer API calls them.
func AdminKey(secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("flixer-streamer:admin:v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *Handler) authorizeAdmin(w http.ResponseWriter, r *http.Request) bool {
	provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(provided), []byte(AdminKey(h.secret))) != 1 {
		h.writeError(w, http.StatusUnauthorized, "invalid_admin_key", "Admin access denied")
		return false
	}
	return true
}

// handleAdmin serves internal streamer maintenance endpoints.
func (h *Handler) handleAdmin(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeAdmin(w, r) {
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/"), "/")
	id, hasID := strings.CutPrefix(path, "sessions/")

	switch {
	case path == "transcode-cache/cleanup" && r.Method == http.MethodPost:
		h.cleanupTranscodeCache(w)
	case path == "transcoding/capabilities" && r.Method == http.MethodGet:
		h.transcodingCapabilities(w, r)
	case path == "transcoding/test" && r.Method == http.MethodPost:
		h.testTranscoding(w, r)
	case path == "sessions" && r.Method == http.MethodGet:
		sessions, maxConcurrent := []any{}, 0
		hwAccel := "none"
		if h.transcoder != nil {
			maxConcurrent = h.transcoder.MaxConcurrent()
			hwAccel = h.transcoder.Settings().HWAccel
			for _, session := range h.transcoder.Sessions() {
				sessions = append(sessions, session)
			}
		}
		gpu := h.gpuCollector.Collect(r.Context(), hwAccel)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"transcodingAvailable": h.transcoder != nil,
			"maxTranscodes":        maxConcurrent,
			"activeTranscodes":     h.activeTranscodes(),
			"sessions":             sessions,
			"gpu":                  gpu,
		})
	case hasID && id != "" && !strings.Contains(id, "/") && r.Method == http.MethodDelete:
		if h.transcoder == nil || !h.transcoder.CancelSession(id) {
			h.writeError(w, http.StatusNotFound, "session_not_found", "Session not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(path, "radio/stations/") && r.Method == http.MethodPost:
		rest := strings.TrimPrefix(path, "radio/stations/")
		parts := strings.Split(rest, "/")
		if len(parts) != 2 || parts[0] == "" {
			http.NotFound(w, r)
			return
		}
		if h.radio == nil {
			h.writeError(w, http.StatusServiceUnavailable, "radio_unavailable", "Radio manager is unavailable")
			return
		}
		switch parts[1] {
		case "start":
			h.radio.Start(parts[0])
		case "skip":
			h.radio.Skip(parts[0])
		case "seek-tail":
			h.radio.SeekTail(parts[0])
		case "stop":
			h.radio.Stop(parts[0])
		default:
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case path == "sessions" || hasID || path == "transcode-cache/cleanup" || path == "transcoding/capabilities" || path == "transcoding/test":
		allow := "GET, DELETE"
		if path == "transcode-cache/cleanup" || path == "transcoding/test" {
			allow = http.MethodPost
		} else if path == "transcoding/capabilities" {
			allow = http.MethodGet
		}
		w.Header().Set("Allow", allow)
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) ffmpegExecutable() string {
	if h.transcoder != nil && h.transcoder.FFmpegPath() != "" {
		return h.transcoder.FFmpegPath()
	}
	if env := strings.TrimSpace(os.Getenv("FFMPEG_PATH")); env != "" {
		return env
	}
	return "ffmpeg"
}

func (h *Handler) transcodingCapabilities(w http.ResponseWriter, r *http.Request) {
	caps := transcode.ProbeCapabilities(r.Context(), h.ffmpegExecutable())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(caps)
}

func (h *Handler) testTranscoding(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HWAccel        string  `json:"hwAccel"`
		Preset         string  `json:"preset"`
		CRF            int     `json:"crf"`
		Threads        int     `json:"threads"`
		MaxBitrateMbps float64 `json:"maxBitrateMbps"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_request", "Invalid transcode test payload")
		return
	}
	result := transcode.TestEncode(r.Context(), h.ffmpegExecutable(), transcode.Settings{
		HWAccel:        body.HWAccel,
		Preset:         body.Preset,
		CRF:            body.CRF,
		Threads:        body.Threads,
		MaxBitrateKbps: int(body.MaxBitrateMbps * 1000),
	})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}

func (h *Handler) cleanupTranscodeCache(w http.ResponseWriter) {
	removed, err := removeExpiredTranscodeFiles(h.transcodeDir, time.Now().Add(-24*time.Hour))
	if err != nil {
		h.logger.Error("could not clean transcode cache", "error", err)
		h.writeError(w, http.StatusInternalServerError, "transcode_cache_cleanup_failed", "Could not clean transcode cache")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]int{"removed": removed})
}

func removeExpiredTranscodeFiles(directory string, cutoff time.Time) (int, error) {
	if directory == "" {
		return 0, errors.New("transcode directory is not configured")
	}
	root, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !root.IsDir() || root.Mode()&fs.ModeSymlink != 0 {
		return 0, errors.New("transcode directory must be a real directory")
	}

	removed := 0
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == directory || entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		removed++
		return nil
	})
	return removed, err
}
