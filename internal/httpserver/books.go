package httpserver

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/flixermedia/flixer-streamer/internal/media"
	"github.com/flixermedia/flixer-streamer/internal/token"
)

func isSupportedBookExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".epub", ".pdf", ".cbz", ".txt", ".m4b", ".mp3", ".m4a":
		return true
	default:
		return false
	}
}

func (h *Handler) handleBook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	raw := strings.TrimPrefix(r.URL.Path, "/books/")
	if raw == "" || strings.Contains(raw, "/") {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid book token is required")
		return
	}
	claims, err := token.Validate(raw, h.secret, time.Now())
	if err != nil {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid book token is required")
		return
	}
	locator, err := token.DecryptLocator(claims.MediaLocator, h.secret)
	if err != nil || locator.Type != "book" || !claims.Direct {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid book token is required")
		return
	}
	if !h.pluginAllows(r.Context(), claims) {
		h.writeError(w, http.StatusForbidden, "plugin_denied", "Reading is not allowed")
		return
	}
	if !isSupportedBookExt(filepath.Ext(locator.RelativePath)) {
		h.writeError(w, http.StatusNotFound, "media_not_found", "Book is not available")
		return
	}
	path, err := h.resolver.Resolve(locator.RootID, locator.RelativePath)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, media.ErrInvalidLocator) {
		h.writeError(w, http.StatusNotFound, "media_not_found", "Book is not available")
		return
	}
	if err != nil {
		h.logger.Error("resolve book failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve book")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			h.writeError(w, http.StatusNotFound, "media_not_found", "Book is not available")
			return
		}
		h.logger.Error("open book failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve book")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		h.logger.Error("inspect book failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve book")
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Length, Content-Range")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}
