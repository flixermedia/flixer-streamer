package radio

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flixermedia/flixer-streamer/internal/media"
)

const (
	radioContext      = "flixer-streamer:radio:v1"
	pcmBytesPerSecond = 44100 * 2 * 2
	silenceFilter     = "silenceremove=start_periods=1:start_threshold=-45dB:stop_periods=-1:stop_duration=1.2:stop_threshold=-50dB"
)

type TrackInstruction struct {
	ID                 string  `json:"id"`
	Title              string  `json:"title"`
	RootID             string  `json:"rootId"`
	RelativePath       string  `json:"relativePath"`
	StartOffsetSeconds float64 `json:"startOffsetSeconds"`
}

type DJBreakInstruction struct {
	AudioURL   string `json:"audioUrl"`
	DurationMs int    `json:"durationMs"`
	Transcript string `json:"transcript"`
	Generator  string `json:"generator"`
}

type NextInstruction struct {
	Stop             bool                `json:"stop"`
	StationName      string              `json:"stationName"`
	StationTagline   string              `json:"stationTagline"`
	AudioBitrateKbps int                 `json:"audioBitrateKbps"`
	CrossfadeSeconds float64             `json:"crossfadeSeconds"`
	DuckingVolume    float64             `json:"duckingVolume"`
	DJVoiceVolume    float64             `json:"djVoiceVolume"`
	IdleGraceSeconds int                 `json:"idleGraceSeconds"`
	PauseWhenIdle    bool                `json:"pauseWhenIdle"`
	Track            *TrackInstruction   `json:"track"`
	DJBreak          *DJBreakInstruction `json:"djBreak"`
}

type EventPayload struct {
	Type          string `json:"type"`
	ListenerCount int    `json:"listenerCount,omitempty"`
}

// Manager runs live radio station ffmpeg pipelines and fans out MP3 audio to listeners.
type Manager struct {
	flixerURL  string
	secret     []byte
	resolver   *media.Resolver
	ffmpegPath string
	logger     *slog.Logger
	client     *http.Client

	mu       sync.Mutex
	stations map[string]*stationRuntime
}

type stationRuntime struct {
	id            string
	manager       *Manager
	mu            sync.Mutex
	listeners     map[chan []byte]struct{}
	running       bool
	manualIngest  bool
	stopRequested bool
	skipRequested bool
	seekTail      bool
	idleTimer     *time.Timer
	cancel        context.CancelFunc
	decoderCmd    *exec.Cmd
	encoderCmd    *exec.Cmd
	encoderStdin  io.WriteCloser
	idleGraceSec  int
	pauseWhenIdle bool
}

// NewManager creates a radio broadcast manager backed by flixer's control plane.
func NewManager(flixerURL string, secret []byte, resolver *media.Resolver, ffmpegPath string, logger *slog.Logger) *Manager {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Manager{
		flixerURL:  strings.TrimRight(strings.TrimSpace(flixerURL), "/"),
		secret:     append([]byte(nil), secret...),
		resolver:   resolver,
		ffmpegPath: ffmpegPath,
		logger:     logger,
		client:     &http.Client{Timeout: 30 * time.Second},
		stations:   make(map[string]*stationRuntime),
	}
}

// FFmpegPath returns the configured ffmpeg binary path.
func (m *Manager) FFmpegPath() string {
	return m.ffmpegPath
}

func (m *Manager) getOrCreate(stationID string) *stationRuntime {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, ok := m.stations[stationID]
	if !ok {
		rt = &stationRuntime{
			id:            stationID,
			manager:       m,
			listeners:     make(map[chan []byte]struct{}),
			idleGraceSec:  10,
			pauseWhenIdle: true,
		}
		m.stations[stationID] = rt
	}
	return rt
}

// Subscribe attaches a listener to stationID, starting its broadcast if needed.
func (m *Manager) Subscribe(stationID string) (<-chan []byte, func()) {
	rt := m.getOrCreate(stationID)
	ch := make(chan []byte, 64)

	rt.mu.Lock()
	if rt.idleTimer != nil {
		rt.idleTimer.Stop()
		rt.idleTimer = nil
	}
	rt.listeners[ch] = struct{}{}
	count := len(rt.listeners)
	shouldStart := !rt.running && !rt.manualIngest
	if shouldStart {
		rt.running = true
		rt.stopRequested = false
	}
	rt.mu.Unlock()

	m.sendEventAsync(stationID, EventPayload{Type: "listeners", ListenerCount: count})
	if shouldStart {
		go rt.runLoop()
	}

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			rt.removeListener(ch)
		})
	}
}

// Start ensures the station broadcast loop is running (used for permanent stations).
func (m *Manager) Start(stationID string) {
	rt := m.getOrCreate(stationID)
	rt.mu.Lock()
	shouldStart := !rt.running
	if shouldStart {
		rt.running = true
		rt.stopRequested = false
	}
	rt.mu.Unlock()
	if shouldStart {
		go rt.runLoop()
	}
}

// Skip stops the currently decoding track so the station advances immediately.
func (m *Manager) Skip(stationID string) {
	m.mu.Lock()
	rt := m.stations[stationID]
	m.mu.Unlock()
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.skipRequested = true
	cmd := rt.decoderCmd
	rt.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// SeekTail jumps to near the end of the current track on the next decoder pass.
func (m *Manager) SeekTail(stationID string) {
	m.mu.Lock()
	rt := m.stations[stationID]
	m.mu.Unlock()
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.seekTail = true
	rt.skipRequested = true
	cmd := rt.decoderCmd
	rt.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// Stop tears down the station broadcast and disconnects all listeners.
func (m *Manager) Stop(stationID string) {
	m.mu.Lock()
	rt := m.stations[stationID]
	m.mu.Unlock()
	if rt == nil {
		return
	}
	rt.stopNow()
}

// ListenerCount returns the active listener count for stationID.
func (m *Manager) ListenerCount(stationID string) int {
	m.mu.Lock()
	rt := m.stations[stationID]
	m.mu.Unlock()
	if rt == nil {
		return 0
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.listeners)
}

func (rt *stationRuntime) removeListener(ch chan []byte) {
	rt.mu.Lock()
	if _, ok := rt.listeners[ch]; ok {
		delete(rt.listeners, ch)
		close(ch)
	}
	count := len(rt.listeners)
	pauseWhenIdle := rt.pauseWhenIdle
	grace := rt.idleGraceSec
	if count == 0 && pauseWhenIdle && rt.running && !rt.manualIngest {
		if grace < 2 {
			grace = 2
		}
		if rt.idleTimer != nil {
			rt.idleTimer.Stop()
		}
		rt.idleTimer = time.AfterFunc(time.Duration(grace)*time.Second, func() {
			rt.mu.Lock()
			empty := len(rt.listeners) == 0 && rt.pauseWhenIdle
			rt.mu.Unlock()
			if empty {
				rt.stopNow()
			}
		})
	}
	rt.mu.Unlock()

	rt.manager.sendEventAsync(rt.id, EventPayload{Type: "listeners", ListenerCount: count})
}

// StartManualIngest prepares a station's MP3 encoder for live manual audio input (RTMP or WebSocket).
func (m *Manager) StartManualIngest(stationID string, bitrateKbps int) (io.WriteCloser, func(), error) {
	rt := m.getOrCreate(stationID)
	rt.stopNow()

	rt.mu.Lock()
	if rt.idleTimer != nil {
		rt.idleTimer.Stop()
		rt.idleTimer = nil
	}
	rt.running = true
	rt.manualIngest = true
	rt.stopRequested = false
	rt.pauseWhenIdle = false
	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	rt.mu.Unlock()

	stdin, err := rt.ensureEncoder(ctx, bitrateKbps)
	if err != nil {
		cancel()
		rt.mu.Lock()
		rt.running = false
		rt.manualIngest = false
		rt.mu.Unlock()
		return nil, nil, err
	}

	m.sendEventAsync(stationID, EventPayload{Type: "ingest-started", ListenerCount: m.ListenerCount(stationID)})

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			rt.mu.Lock()
			rt.manualIngest = false
			rt.mu.Unlock()
			rt.stopNow()
			m.sendEventAsync(stationID, EventPayload{Type: "ingest-stopped", ListenerCount: m.ListenerCount(stationID)})
		})
	}
	return stdin, cleanup, nil
}

// VerifyRTMPPublish checks with flixer whether the global stream key and station ID are authorized for RTMP publishing.
func (m *Manager) VerifyRTMPPublish(ctx context.Context, streamKey, stationID string) (int, bool, error) {
	if strings.TrimSpace(m.flixerURL) == "" {
		return 192, false, errors.New("flixer URL not configured")
	}
	body, _ := json.Marshal(map[string]string{
		"streamKey": streamKey,
		"stationId": stationID,
	})
	endpoint := fmt.Sprintf("%s/api/streamer/radio/rtmp/auth", strings.TrimRight(m.flixerURL, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 192, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	m.signRequest(req)

	resp, err := m.client.Do(req)
	if err != nil {
		return 192, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 192, false, fmt.Errorf("rtmp auth returned status %d", resp.StatusCode)
	}
	var out struct {
		Allowed          bool `json:"allowed"`
		AudioBitrateKbps int  `json:"audioBitrateKbps"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 192, false, err
	}
	if out.AudioBitrateKbps < 96 {
		out.AudioBitrateKbps = 192
	}
	return out.AudioBitrateKbps, out.Allowed, nil
}

func (rt *stationRuntime) stopNow() {
	rt.mu.Lock()
	if rt.idleTimer != nil {
		rt.idleTimer.Stop()
		rt.idleTimer = nil
	}
	rt.stopRequested = true
	cancel := rt.cancel
	dec := rt.decoderCmd
	enc := rt.encoderCmd
	stdin := rt.encoderStdin
	rt.decoderCmd = nil
	rt.encoderCmd = nil
	rt.encoderStdin = nil
	for ch := range rt.listeners {
		delete(rt.listeners, ch)
		close(ch)
	}
	rt.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if dec != nil && dec.Process != nil {
		_ = dec.Process.Kill()
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	if enc != nil && enc.Process != nil {
		_ = enc.Process.Kill()
	}
}

func (rt *stationRuntime) fanOut(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	cp := make([]byte, len(chunk))
	copy(cp, chunk)

	rt.mu.Lock()
	defer rt.mu.Unlock()
	for ch := range rt.listeners {
		select {
		case ch <- cp:
		default:
			// Drop slow listener rather than stalling the live broadcast for everyone.
			delete(rt.listeners, ch)
			close(ch)
		}
	}
}

func (rt *stationRuntime) ensureEncoder(ctx context.Context, bitrateKbps int) (io.WriteCloser, error) {
	rt.mu.Lock()
	if rt.encoderCmd != nil && rt.encoderStdin != nil {
		stdin := rt.encoderStdin
		rt.mu.Unlock()
		return stdin, nil
	}
	rt.mu.Unlock()

	if bitrateKbps < 96 || bitrateKbps > 320 {
		bitrateKbps = 192
	}
	cmd := exec.CommandContext(
		ctx,
		rt.manager.ffmpegPath,
		"-re", "-f", "s16le", "-ar", "44100", "-ac", "2", "-i", "pipe:0",
		"-f", "mp3", "-ar", "44100", "-ac", "2", "-b:a", strconv.Itoa(bitrateKbps)+"k", "pipe:1",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	rt.mu.Lock()
	rt.encoderCmd = cmd
	rt.encoderStdin = stdin
	rt.mu.Unlock()

	go func() {
		buf := make([]byte, 16*1024)
		for {
			n, readErr := stdout.Read(buf)
			if n > 0 {
				rt.fanOut(buf[:n])
			}
			if readErr != nil {
				break
			}
		}
		_ = cmd.Wait()
		rt.mu.Lock()
		if rt.encoderCmd == cmd {
			rt.encoderCmd = nil
			rt.encoderStdin = nil
		}
		rt.mu.Unlock()
	}()

	return stdin, nil
}

func (rt *stationRuntime) runLoop() {
	ctx, cancel := context.WithCancel(context.Background())
	rt.mu.Lock()
	rt.cancel = cancel
	rt.mu.Unlock()

	defer func() {
		rt.stopNow()
		rt.mu.Lock()
		rt.running = false
		rt.cancel = nil
		rt.mu.Unlock()
		rt.manager.sendEventAsync(rt.id, EventPayload{Type: "stopped", ListenerCount: 0})
	}()

	var prevTailPcm []byte
	for {
		rt.mu.Lock()
		stopped := rt.stopRequested
		seekTail := rt.seekTail
		rt.seekTail = false
		rt.skipRequested = false
		listenerCount := len(rt.listeners)
		rt.mu.Unlock()
		if stopped {
			return
		}

		next, err := rt.manager.fetchNext(ctx, rt.id, listenerCount, seekTail)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			rt.manager.logger.Warn("radio next-track request failed", "station", rt.id, "error", err)
			return
		}
		if next.Stop || next.Track == nil {
			return
		}

		rt.mu.Lock()
		rt.idleGraceSec = next.IdleGraceSeconds
		rt.pauseWhenIdle = next.PauseWhenIdle
		rt.mu.Unlock()

		resolvedPath, err := rt.manager.resolver.Resolve(next.Track.RootID, next.Track.RelativePath)
		if err != nil {
			rt.manager.logger.Warn("radio track path could not be resolved", "station", rt.id, "track", next.Track.Title, "error", err)
			prevTailPcm = nil
			continue
		}

		var djPath string
		if next.DJBreak != nil && next.DJBreak.AudioURL != "" && next.DJBreak.DurationMs > 0 {
			downloaded, dlErr := rt.manager.downloadTempAudio(ctx, next.DJBreak.AudioURL)
			if dlErr != nil {
				rt.manager.logger.Warn("radio dj audio download failed", "station", rt.id, "error", dlErr)
			} else {
				djPath = downloaded
			}
		}

		stdin, err := rt.ensureEncoder(ctx, next.AudioBitrateKbps)
		if err != nil {
			if djPath != "" {
				_ = os.Remove(djPath)
			}
			rt.manager.logger.Error("radio encoder failed to start", "station", rt.id, "error", err)
			return
		}

		rt.manager.sendEventAsync(rt.id, EventPayload{Type: "track-started", ListenerCount: rt.manager.ListenerCount(rt.id)})
		var djTimer *time.Timer
		if djPath != "" && next.DJBreak != nil {
			rt.manager.sendEventAsync(rt.id, EventPayload{Type: "dj-started"})
			djTimer = time.AfterFunc(time.Duration(next.DJBreak.DurationMs+2000)*time.Millisecond, func() {
				rt.manager.sendEventAsync(rt.id, EventPayload{Type: "dj-ended"})
			})
		}

		if seekTail {
			prevTailPcm = nil
		}
		nextTail, decErr := rt.streamSinglePassTrack(ctx, stdin, resolvedPath, prevTailPcm, djPath, next)
		if djTimer != nil {
			djTimer.Stop()
		}
		if djPath != "" {
			_ = os.Remove(djPath)
		}
		if decErr != nil {
			rt.mu.Lock()
			intentional := rt.stopRequested || rt.skipRequested
			rt.mu.Unlock()
			if !intentional {
				rt.manager.logger.Warn("radio track decode failed", "station", rt.id, "track", next.Track.Title, "error", decErr)
			}
			prevTailPcm = nil
			continue
		}
		prevTailPcm = nextTail
	}
}

func buildDecoderArgs(trackPath, tailFile, djPath string, prevTailLen int, next NextInstruction) ([]string, int) {
	fadeSec := next.CrossfadeSeconds
	if fadeSec < 0 {
		fadeSec = 0
	}
	fadeBytes := int(fadeSec * pcmBytesPerSecond)
	fadeBytes -= fadeBytes % 4
	if fadeBytes < 0 {
		fadeBytes = 0
	}

	djSec := 0.0
	if djPath != "" && next.DJBreak != nil && next.DJBreak.DurationMs > 0 {
		djSec = float64(next.DJBreak.DurationMs) / 1000.0
	}
	hasTail := tailFile != "" && prevTailLen >= pcmBytesPerSecond && fadeSec > 0 && next.Track.StartOffsetSeconds <= 0

	var args []string
	if hasTail {
		args = append(args, "-f", "s16le", "-ar", "44100", "-ac", "2", "-i", tailFile)
	}
	if next.Track.StartOffsetSeconds > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.2f", next.Track.StartOffsetSeconds))
	}
	args = append(args, "-i", trackPath)
	if djPath != "" && djSec > 0 {
		args = append(args, "-i", djPath)
	}

	nextInputIdx := 0
	if hasTail {
		nextInputIdx = 1
	}
	filters := []string{
		fmt.Sprintf("[%d:a]%s,aformat=sample_rates=44100:channel_layouts=stereo[next_clean]", nextInputIdx, silenceFilter),
	}

	musicLabel := "[next_clean]"
	if hasTail {
		actualFade := fadeSec
		maxFade := (float64(prevTailLen) / pcmBytesPerSecond) * 0.9
		if maxFade < actualFade {
			actualFade = maxFade
		}
		filters = append(filters, fmt.Sprintf("[0:a][next_clean]acrossfade=d=%.2f:c1=qsin:c2=qsin[xfaded]", actualFade))
		musicLabel = "[xfaded]"
	}

	outLabel := musicLabel
	if djPath != "" && djSec > 0 {
		djIdx := 1
		if hasTail {
			djIdx = 2
		}
		rampDown := 1.6
		djDelaySec := 1.9
		djDelayMs := int(djDelaySec * 1000)
		holdEnd := fmt.Sprintf("%.2f", djDelaySec+djSec+0.15)
		rampUpEnd := fmt.Sprintf("%.2f", djDelaySec+djSec+0.15+2.0)
		d := next.DuckingVolume
		if d < 0.05 || d > 0.8 {
			d = 0.18
		}
		djVol := next.DJVoiceVolume
		if djVol < 0.1 || djVol > 2.0 {
			djVol = 1.0
		}
		dStr := fmt.Sprintf("%.2f", d)
		volExpr := fmt.Sprintf("if(lt(t,%.1f),1-(1-%s)*(t/%.1f),if(lt(t,%s),%s,if(lt(t,%s),%s+(1-%s)*((t-%s)/2.0),1)))", rampDown, dStr, rampDown, holdEnd, dStr, rampUpEnd, dStr, dStr, holdEnd)
		filters = append(filters, fmt.Sprintf("%svolume='%s':eval=frame[ducked]", musicLabel, volExpr))
		filters = append(filters, fmt.Sprintf("[%d:a]aformat=sample_rates=44100:channel_layouts=stereo,volume=%.2f,adelay=%d|%d[dj]", djIdx, djVol, djDelayMs, djDelayMs))
		filters = append(filters, "[ducked][dj]amix=inputs=2:duration=first:dropout_transition=2:normalize=0[mixed]")
		outLabel = "[mixed]"
	}

	args = append(args, "-filter_complex", strings.Join(filters, ";"), "-map", outLabel, "-vn", "-f", "s16le", "-ar", "44100", "-ac", "2", "pipe:1")
	return args, fadeBytes
}

func (rt *stationRuntime) streamSinglePassTrack(ctx context.Context, encoderStdin io.WriteCloser, trackPath string, prevTailPcm []byte, djPath string, next NextInstruction) ([]byte, error) {
	var tailFile string
	if len(prevTailPcm) >= pcmBytesPerSecond && next.CrossfadeSeconds > 0 && next.Track.StartOffsetSeconds <= 0 {
		f, err := os.CreateTemp("", "flixer-radio-tail-*.pcm")
		if err == nil {
			tailFile = f.Name()
			_, _ = f.Write(prevTailPcm)
			_ = f.Close()
			defer func() { _ = os.Remove(tailFile) }()
		}
	}

	args, fadeBytes := buildDecoderArgs(trackPath, tailFile, djPath, len(prevTailPcm), next)
	cmd := exec.CommandContext(ctx, rt.manager.ffmpegPath, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	rt.mu.Lock()
	rt.decoderCmd = cmd
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		if rt.decoderCmd == cmd {
			rt.decoderCmd = nil
		}
		rt.mu.Unlock()
	}()

	var tail []byte
	buf := make([]byte, 32*1024)
	for {
		n, readErr := stdout.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if fadeBytes <= 0 {
				if _, wErr := encoderStdin.Write(chunk); wErr != nil {
					return nil, wErr
				}
			} else {
				combined := append(tail, chunk...)
				if len(combined) > fadeBytes {
					emitLen := len(combined) - fadeBytes
					if _, wErr := encoderStdin.Write(combined[:emitLen]); wErr != nil {
						return nil, wErr
					}
					tail = append([]byte(nil), combined[emitLen:]...)
				} else {
					tail = combined
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			_ = cmd.Wait()
			return nil, readErr
		}
	}

	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("ffmpeg exited: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return tail, nil
}

func (m *Manager) signRequest(req *http.Request) {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, m.secret)
	_, _ = mac.Write([]byte(radioContext + ":" + ts))
	req.Header.Set("X-Streamer-Timestamp", ts)
	req.Header.Set("X-Streamer-Signature", hex.EncodeToString(mac.Sum(nil)))
}

func (m *Manager) fetchNext(ctx context.Context, stationID string, listenerCount int, seekTail bool) (NextInstruction, error) {
	if m.flixerURL == "" {
		return NextInstruction{}, errors.New("FLIXER_URL is not configured")
	}
	payload, _ := json.Marshal(map[string]any{"listenerCount": listenerCount, "seekTail": seekTail})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/streamer/radio/stations/%s/next", m.flixerURL, stationID), bytes.NewReader(payload))
	if err != nil {
		return NextInstruction{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	m.signRequest(req)

	resp, err := m.client.Do(req)
	if err != nil {
		return NextInstruction{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return NextInstruction{}, fmt.Errorf("flixer returned status %d", resp.StatusCode)
	}
	var next NextInstruction
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&next); err != nil {
		return NextInstruction{}, err
	}
	return next, nil
}

func (m *Manager) downloadTempAudio(ctx context.Context, audioPath string) (string, error) {
	targetURL := audioPath
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		targetURL = m.flixerURL + "/" + strings.TrimLeft(audioPath, "/")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}
	m.signRequest(req)

	resp, err := m.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("dj audio returned status %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", "flixer-radio-dj-*.mp3")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, io.LimitReader(resp.Body, 32<<20)); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return filepath.Clean(tmpPath), nil
}

func (m *Manager) sendEventAsync(stationID string, payload EventPayload) {
	if m.flixerURL == "" || len(m.secret) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/streamer/radio/stations/%s/event", m.flixerURL, stationID), bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		m.signRequest(req)
		resp, err := m.client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
}
