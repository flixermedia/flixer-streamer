package httpserver

import (
	"net/http"
	"strings"
	"time"

	"github.com/flixermedia/flixer-streamer/internal/token"
)

func (h *Handler) handleRadio(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/radio/ingest/") {
		h.handleRadioIngest(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if h.radio == nil {
		h.writeError(w, http.StatusServiceUnavailable, "radio_unavailable", "Radio streaming is not available")
		return
	}
	rawToken := strings.TrimPrefix(r.URL.Path, "/radio/")
	if rawToken == "" || strings.Contains(rawToken, "/") {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid stream token is required")
		return
	}
	claims, err := token.Validate(rawToken, h.secret, time.Now())
	if err != nil || claims.MediaItemID == "" {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid stream token is required")
		return
	}

	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	ch, unsubscribe := h.radio.Subscribe(claims.MediaItemID)
	defer unsubscribe()

	flusher, _ := w.(http.Flusher)
	for {
		select {
		case <-r.Context().Done():
			return
		case chunk, ok := <-ch:
			if !ok {
				return
			}
			if _, err := w.Write(chunk); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}
