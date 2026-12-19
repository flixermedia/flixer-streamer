package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flixermedia/flixer-streamer/internal/flixer"
	"github.com/flixermedia/flixer-streamer/internal/media"
	"github.com/flixermedia/flixer-streamer/internal/radio"
	"github.com/flixermedia/flixer-streamer/internal/token"
	"github.com/flixermedia/flixer-streamer/internal/transcode"
)

type Options struct {
	Secret       []byte
	Resolver     *media.Resolver
	TranscodeDir string
	TrickplayDir string
	// SubtitleDir holds subtitles the indexer stored for videos in read-only media folders.
	SubtitleDir string
	// LyricsDir holds lyrics the indexer downloaded, named <track id>.lrc.
	LyricsDir      string
	Transcoder         *transcode.Transcoder
	Radio              *radio.Manager
	PluginHooks        PluginHooks
	PermissionReporter *flixer.PermissionReporter
	AllowedOrigins     []string
	Logger             *slog.Logger
}

type Handler struct {
	secret             []byte
	resolver           *media.Resolver
	transcodeDir       string
	trickplayDir       string
	subtitleDir        string
	lyricsDir          string
	transcoder         *transcode.Transcoder
	radio              *radio.Manager
	gpuCollector       transcode.GPUCollector
	pluginHooks        PluginHooks
	permissionReporter *flixer.PermissionReporter
	live               *liveProxy
	allowedOrigins     map[string]struct{}
	logger             *slog.Logger
}

func NewHandler(options Options) http.Handler {
	origins := make(map[string]struct{}, len(options.AllowedOrigins))
	for _, origin := range options.AllowedOrigins {
		origins[origin] = struct{}{}
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		secret:         options.Secret,
		resolver:       options.Resolver,
		transcodeDir:   options.TranscodeDir,
		trickplayDir:   options.TrickplayDir,
		subtitleDir:    options.SubtitleDir,
		lyricsDir:      options.LyricsDir,
		transcoder:         options.Transcoder,
		radio:              options.Radio,
		pluginHooks:        options.PluginHooks,
		permissionReporter: options.PermissionReporter,
		live:               newLiveProxy(),
		allowedOrigins: origins,
		logger:         logger,
	}
	return h.withLogging(http.HandlerFunc(h.route))
}

func (h *Handler) reportPermission(operation, path string, err error) {
	if h.permissionReporter == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.permissionReporter.Report(ctx, operation, path, err)
	}()
}

func (h *Handler) route(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/streamer/") {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/streamer")
	}
	isRadioIngest := strings.HasPrefix(r.URL.Path, "/api/v1/radio/ingest/")
	if !isRadioIngest && !h.applyCORS(w, r) {
		h.writeError(w, http.StatusForbidden, "origin_not_allowed", "Origin is not allowed")
		return
	}
	if r.Method == http.MethodOptions {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Range, If-Range, If-Modified-Since")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	switch {
	case r.URL.Path == "/healthz" || r.URL.Path == "/streamer/healthz":
		h.handleHealth(w, r)
	case r.URL.Path == "/api/v1/streams" || r.URL.Path == "/api/v1/streams/":
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid stream token is required")
	case r.URL.Path == "/api/v1/books" || r.URL.Path == "/api/v1/books/":
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid book token is required")
	case strings.HasPrefix(r.URL.Path, "/api/v1/streams/"):
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/streams/")
		token, sub, hasSub := strings.Cut(rest, "/")
		if !hasSub || sub == "" {
			r.URL.Path = "/stream/" + token
			h.handleStream(w, r)
			return
		}
		switch {
		case sub == "info":
			r.URL.Path = "/info/" + token
			h.handleInfo(w, r)
		case sub == "subtitles":
			r.URL.Path = "/subtitles/" + token
			h.handleSubtitles(w, r)
		case sub == "lyrics":
			r.URL.Path = "/lyrics/" + token
			h.handleLyrics(w, r)
		case strings.HasPrefix(sub, "hls/"):
			r.URL.Path = "/hls/" + token + "/" + strings.TrimPrefix(sub, "hls/")
			h.handleHLS(w, r)
		case strings.HasPrefix(sub, "trickplay/"):
			r.URL.Path = "/trickplay/" + token + "/" + strings.TrimPrefix(sub, "trickplay/")
			h.handleTrickplay(w, r)
		default:
			http.NotFound(w, r)
		}
	case strings.HasPrefix(r.URL.Path, "/api/v1/trailers/"):
		r.URL.Path = "/trailer/" + strings.TrimPrefix(r.URL.Path, "/api/v1/trailers/")
		h.handleTrailer(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/live/"):
		r.URL.Path = "/live/" + strings.TrimPrefix(r.URL.Path, "/api/v1/live/")
		h.handleLive(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/books/"):
		r.URL.Path = "/books/" + strings.TrimPrefix(r.URL.Path, "/api/v1/books/")
		h.handleBook(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/radio/"):
		r.URL.Path = "/radio/" + strings.TrimPrefix(r.URL.Path, "/api/v1/radio/")
		h.handleRadio(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/admin/"):
		r.URL.Path = "/admin/" + strings.TrimPrefix(r.URL.Path, "/api/v1/admin/")
		h.handleAdmin(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	h.writeData(w, http.StatusOK, map[string]any{"status": "ok", "version": appVersion(), "activeTranscodes": h.activeTranscodes()})
}

func (h *Handler) activeTranscodes() int {
	if h.transcoder == nil {
		return 0
	}
	return h.transcoder.Active()
}

// authorize validates the token in the URL path after prefix and returns the
// canonical media path. It writes the error response itself on failure.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, prefix string) (token.Locator, bool) {
	locator, _, ok := h.authorizeToken(w, r, strings.TrimPrefix(r.URL.Path, prefix))
	return locator, ok
}

type PluginHooks interface {
	Run(context.Context, flixer.PluginHookRequest) (flixer.PluginHookResult, error)
}

func (h *Handler) authorizeToken(w http.ResponseWriter, r *http.Request, rawToken string) (token.Locator, token.Claims, bool) {
	if rawToken == "" || strings.Contains(rawToken, "/") {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid stream token is required")
		return token.Locator{}, token.Claims{}, false
	}
	claims, err := token.Validate(rawToken, h.secret, time.Now())
	if err != nil {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid stream token is required")
		return token.Locator{}, token.Claims{}, false
	}
	locator, err := token.DecryptLocator(claims.MediaLocator, h.secret)
	if err != nil || locator.Type != "" {
		h.writeError(w, http.StatusUnauthorized, "invalid_token", "A valid stream token is required")
		return token.Locator{}, token.Claims{}, false
	}
	if !h.pluginAllows(r.Context(), claims) {
		h.writeError(w, http.StatusForbidden, "plugin_denied", "Playback is not allowed")
		return token.Locator{}, token.Claims{}, false
	}
	return locator, claims, true
}

func (h *Handler) pluginHook(ctx context.Context, hook string, claims token.Claims, height int, duration float64) flixer.PluginHookResult {
	if h.pluginHooks == nil {
		return flixer.PluginHookResult{}
	}
	result, err := h.pluginHooks.Run(ctx, flixer.PluginHookRequest{Hook: hook, UserID: claims.UserID, ItemID: claims.MediaItemID, SessionID: claims.PlaySessionID, Height: height, DurationSeconds: duration})
	if err != nil {
		h.logger.Warn("streamer plugin hook unavailable; using core behavior", "hook", hook)
		return flixer.PluginHookResult{}
	}
	return result
}

func (h *Handler) pluginAllows(ctx context.Context, claims token.Claims) bool {
	result := h.pluginHook(ctx, "authorize", claims, 0, 0)
	return result.Allowed == nil || *result.Allowed
}

func (h *Handler) pluginOptions(ctx context.Context, claims token.Claims, options transcode.Options) transcode.Options {
	result := h.pluginHook(ctx, "processing", claims, options.Height, 0)
	if result.MaxHeight != nil && *result.MaxHeight > 0 && transcode.ValidHeight(*result.MaxHeight) && (options.Height == 0 || *result.MaxHeight < options.Height) {
		options.Height = *result.MaxHeight
	}
	return options
}

// sessionMeta describes the playback session for the admin API.
func sessionMeta(r *http.Request, claims token.Claims, locator token.Locator, probe transcode.Probe, delivery string) transcode.SessionMeta {
	remote := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0])
	if remote == "" {
		remote, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	return transcode.SessionMeta{
		ID:         claims.PlaySessionID,
		UserID:     claims.UserID,
		MediaItem:  claims.MediaItemID,
		File:       locator.RelativePath,
		Delivery:   delivery,
		RemoteAddr: remote,
		UserAgent:  r.UserAgent(),
		Source:     probe,
	}
}

func parseOptions(r *http.Request) (transcode.Options, error) {
	var options transcode.Options
	query := r.URL.Query()
	if value := query.Get("height"); value != "" {
		height, err := strconv.Atoi(value)
		if err != nil || !transcode.ValidHeight(height) {
			return options, errors.New("height must be one of 240, 360, 480, 720, 1080")
		}
		options.Height = height
	}
	if value := query.Get("start"); value != "" {
		start, err := strconv.ParseFloat(value, 64)
		if err != nil || start < 0 || start > 7*24*3600 {
			return options, errors.New("start must be a non-negative number of seconds")
		}
		options.StartSeconds = start
	}
	if value := query.Get("audioTrack"); value != "" {
		index, err := strconv.Atoi(value)
		if err != nil || index < 0 {
			return options, errors.New("audioTrack must be a non-negative stream index")
		}
		options.AudioStreamIndex = &index
	}
	if value := query.Get("compat"); value != "" {
		if !transcode.ValidCompat(value) {
			return options, errors.New("compat must be vp9, vp8 or mp3")
		}
		options.Compat = value
	}
	if value := query.Get("audioBitrate"); value != "" {
		bitrate, err := strconv.Atoi(value)
		if err != nil || !transcode.ValidAudioBitrate(bitrate) {
			return options, errors.New("audioBitrate must be one of 128, 160, 192, 224, 256, 320")
		}
		options.AudioBitrateKbps = bitrate
	}
	return options, nil
}

// prepare resolves the media file and decides how it should be delivered.
func (h *Handler) prepare(w http.ResponseWriter, r *http.Request, locator token.Locator, options transcode.Options) (path string, probe transcode.Probe, mode transcode.Mode, ok bool) {
	path, err := h.resolver.Resolve(locator.RootID, locator.RelativePath)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, media.ErrInvalidLocator) {
		h.writeError(w, http.StatusNotFound, "media_not_found", "Media is not available")
		return
	}
	if errors.Is(err, os.ErrPermission) {
		h.logger.Error("resolve media permission denied", "error", err)
		h.reportPermission("resolve", locator.RelativePath, err)
		h.writeError(w, http.StatusForbidden, "media_permission_denied", "The streamer does not have permission to read this media file")
		return
	}
	if err != nil {
		h.logger.Error("resolve media failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve media")
		return
	}
	probe, err = h.transcoder.Probe(r.Context(), path)
	if err != nil {
		if file, openErr := os.Open(path); openErr != nil {
			if errors.Is(openErr, os.ErrPermission) {
				h.logger.Error("probe media permission denied", "error", openErr)
				h.reportPermission("probe", path, openErr)
				h.writeError(w, http.StatusForbidden, "media_permission_denied", "The streamer does not have permission to read this media file")
				return
			}
			if errors.Is(openErr, os.ErrNotExist) {
				h.writeError(w, http.StatusNotFound, "media_not_found", "Media is not available")
				return
			}
		} else {
			_ = file.Close()
		}
		h.logger.Error("probe media failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to inspect media")
		return
	}
	if options.AudioStreamIndex != nil && !probe.HasAudioTrack(*options.AudioStreamIndex) {
		h.writeError(w, http.StatusBadRequest, "invalid_options", "audioTrack must refer to an available audio stream")
		return
	}
	return path, probe, transcode.Decide(filepath.Base(path), probe, options), true
}

func (h *Handler) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	locator, claims, ok := h.authorizeToken(w, r, strings.TrimPrefix(r.URL.Path, "/info/"))
	if !ok {
		return
	}
	if h.transcoder == nil {
		h.writeError(w, http.StatusNotImplemented, "transcoding_unavailable", "ffmpeg is not available on this streamer")
		return
	}
	options, err := parseOptions(r)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_options", err.Error())
		return
	}
	if !isAudioFile(locator.RelativePath) {
		options = h.pluginOptions(r.Context(), claims, options)
	}
	_, probe, mode, ok := h.prepare(w, r, locator, options)
	if !ok {
		return
	}
	if mode == transcode.ModeDirectPlay && !claims.Direct && !isAudioFile(locator.RelativePath) {
		mode = transcode.ModeRemux
	}
	body := map[string]any{
		"directAllowed":    claims.Direct,
		"playMethod":       mode,
		"source":           probe,
		"availableHeights": availableHeights(probe.Height),
	}
	if contentType := audioContentType(locator.RelativePath); contentType != "" {
		// Lets the player check that its browser can decode the file as-is before choosing to skip transcoding.
		body["mimeType"] = contentType
	}
	// A stream-copy seek begins at the keyframe before the request, so tell the
	// player where it really starts to keep subtitles in step.
	if mode == transcode.ModeRemux && options.StartSeconds > 0 {
		if path, err := h.resolver.Resolve(locator.RootID, locator.RelativePath); err == nil {
			if keyframe, err := h.transcoder.KeyframeAtOrBefore(r.Context(), path, options.StartSeconds); err == nil {
				body["keyframeStart"] = keyframe
			} else {
				h.logger.Warn("keyframe lookup failed", "error", err)
			}
		}
	}
	h.writeData(w, http.StatusOK, body)
}

// availableHeights lists requested resolutions that are smaller than the source.
func availableHeights(sourceHeight int) []int {
	heights := []int{}
	for _, height := range transcode.AllowedHeights {
		if height < sourceHeight {
			heights = append(heights, height)
		}
	}
	return heights
}

func (h *Handler) handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		h.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	rawToken := strings.TrimPrefix(r.URL.Path, "/stream/")
	locator, claims, ok := h.authorizeToken(w, r, rawToken)
	if !ok {
		return
	}
	options, err := parseOptions(r)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_options", err.Error())
		return
	}
	if !isAudioFile(locator.RelativePath) {
		options = h.pluginOptions(r.Context(), claims, options)
	}

	if options.AudioBitrateKbps != 0 {
		if !isAudioFile(locator.RelativePath) {
			h.writeError(w, http.StatusBadRequest, "invalid_options", "audioBitrate can only be used with audio files")
			return
		}
		if h.transcoder == nil {
			h.writeError(w, http.StatusNotImplemented, "transcoding_unavailable", "ffmpeg is not available on this streamer")
			return
		}
		path, err := h.resolver.Resolve(locator.RootID, locator.RelativePath)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, media.ErrInvalidLocator) {
			h.writeError(w, http.StatusNotFound, "media_not_found", "Media is not available")
			return
		}
		if err != nil {
			h.logger.Error("resolve audio media failed", "error", err)
			h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve media")
			return
		}
		plan, err := transcode.BuildAudioPlan(path, options.AudioBitrateKbps, options.StartSeconds)
		if err != nil {
			h.writeError(w, http.StatusBadRequest, "invalid_options", "Unsupported audio bitrate")
			return
		}
		plan.Meta = sessionMeta(r, claims, locator, transcode.Probe{}, "progressive")
		h.finishStream(w, r, plan, plan.Mode, "5")
		return
	}

	if h.transcoder != nil && !isAudioFile(locator.RelativePath) {
		path, probe, mode, ok := h.prepare(w, r, locator, options)
		if !ok {
			return
		}
		if mode == transcode.ModeDirectPlay && !claims.Direct {
			// Remux rather than hand over the original bytes.
			mode = transcode.ModeRemux
		}
		if mode != transcode.ModeDirectPlay {
			h.streamProcessed(w, r, path, probe, mode, options, sessionMeta(r, claims, locator, probe, "progressive"))
			return
		}
	} else if options.Height != 0 || options.StartSeconds != 0 || options.AudioStreamIndex != nil {
		h.writeError(w, http.StatusNotImplemented, "transcoding_unavailable", "ffmpeg is not available on this streamer")
		return
	}

	if !claims.Direct {
		h.writeError(w, http.StatusForbidden, "original_not_permitted", "Original quality is not available for this account")
		return
	}

	file, err := h.resolver.Open(locator.RootID, locator.RelativePath)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, media.ErrInvalidLocator) {
		h.writeError(w, http.StatusNotFound, "media_not_found", "Media is not available")
		return
	}
	if err != nil {
		h.logger.Error("open media failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve media")
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		h.logger.Error("inspect media failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve media")
		return
	}
	if contentType := audioContentType(info.Name()); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	} else if contentType := mime.TypeByExtension(filepath.Ext(info.Name())); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Length, Content-Range")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

func (h *Handler) streamProcessed(w http.ResponseWriter, r *http.Request, path string, probe transcode.Probe, mode transcode.Mode, options transcode.Options, meta transcode.SessionMeta) {
	if mode == transcode.ModeRemux && options.StartSeconds > 0 {
		if keyframe, err := h.transcoder.KeyframeAtOrBefore(r.Context(), path, options.StartSeconds); err == nil {
			// Seek just before the keyframe so it is kept; the player's clock starts at the keyframe.
			options.StartSeconds = math.Max(0, keyframe-0.005)
			options.KeyframeStart = true
		} else {
			h.logger.Warn("keyframe lookup failed", "error", err)
		}
	}
	encoder := h.transcoder.Settings()
	if mode == transcode.ModeTranscode {
		var releaseGPU func()
		encoder, releaseGPU = h.transcoder.AcquireGPU(encoder)
		defer releaseGPU()
	}
	options.Encoder = encoder
	plan, err := transcode.BuildPlan(path, probe, mode, options)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_options", "Unsupported playback options")
		return
	}
	plan.Meta = meta
	h.finishStream(w, r, plan, mode, "5")
}

// finishStream runs the plan and maps the outcome to a response.
func (h *Handler) finishStream(w http.ResponseWriter, r *http.Request, plan transcode.Plan, mode transcode.Mode, retryAfter string) {
	err := h.transcoder.Stream(r.Context(), plan, w, r.Method == http.MethodHead)
	switch {
	case errors.Is(err, transcode.ErrCancelled):
		h.logger.Info("session cancelled by administrator", "session", plan.Meta.ID)
		// Abort so the client sees a failed stream instead of a clean end.
		panic(http.ErrAbortHandler)
	case err == nil || r.Context().Err() != nil:
	case errors.Is(err, transcode.ErrBusy):
		w.Header().Set("Retry-After", retryAfter)
		h.writeError(w, http.StatusServiceUnavailable, "transcoder_busy", "Too many active transcodes, try again shortly")
	default:
		h.logger.Error("processed stream failed", "mode", mode, "error", err)
		// Headers are already sent once streaming has begun; writeError only
		// takes effect when ffmpeg failed before producing output.
		h.writeError(w, http.StatusInternalServerError, "stream_failed", "Unable to serve media")
	}
}

func (h *Handler) applyCORS(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	w.Header().Add("Vary", "Origin")
	if _, allowed := h.allowedOrigins[origin]; !allowed {
		return false
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Length, Content-Range")
	return true
}

func (h *Handler) writeData(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (h *Handler) writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
			"details": nil,
		},
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *statusRecorder) ReadFrom(reader io.Reader) (int64, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if readerFrom, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return readerFrom.ReadFrom(reader)
	}
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, reader)
}

func (w *statusRecorder) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, errors.New("response does not implement http.Hijacker")
}

func (w *statusRecorder) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (h *Handler) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := &statusRecorder{ResponseWriter: w}
		started := time.Now()
		next.ServeHTTP(recorder, r)
		route := "other"
		if r.URL.Path == "/healthz" {
			route = "/healthz"
		} else if strings.HasPrefix(r.URL.Path, "/books/") {
			route = "/books/{token}"
		} else if strings.HasPrefix(r.URL.Path, "/stream/") {
			route = "/stream/{token}"
		} else if strings.HasPrefix(r.URL.Path, "/live/") {
			route = "/live/{token}"
		} else if strings.HasPrefix(r.URL.Path, "/info/") {
			route = "/info/{token}"
		}
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		h.logger.Info("http request",
			"method", r.Method,
			"route", route,
			"status", status,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	})
}
