package transcode

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// EncoderCapability describes whether a hardware or software H.264 encoder is compiled into ffmpeg and usable on this host.
type EncoderCapability struct {
	ID        string `json:"id"`
	Codec     string `json:"codec"`
	Compiled  bool   `json:"compiled"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// GPUDeviceOption describes a GPU available for hardware transcoding.
type GPUDeviceOption struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Vendor  string `json:"vendor"`
	HWAccel string `json:"hwAccel"`
}

// Capabilities reports the host/container ffmpeg and GPU transcoding capabilities.
type Capabilities struct {
	FFmpegAvailable    bool                `json:"ffmpegAvailable"`
	FFmpegVersion      string              `json:"ffmpegVersion,omitempty"`
	VaapiDevices       []string            `json:"vaapiDevices"`
	SelectedVaapi      string              `json:"selectedVaapiDevice,omitempty"`
	GPUs               []GPUDeviceOption   `json:"gpus"`
	Encoders           []EncoderCapability `json:"encoders"`
	RecommendedHwAccel string              `json:"recommendedHwAccel"`
}

// TestResult is the outcome of a short synthetic transcode check.
type TestResult struct {
	OK         bool   `json:"ok"`
	HWAccel    string `json:"hwAccel"`
	DurationMs int64  `json:"durationMs"`
	Error      string `json:"error,omitempty"`
}

var encoderCodecs = []struct {
	id    string
	codec string
}{
	{id: "none", codec: "libx264"},
	{id: "nvenc", codec: "h264_nvenc"},
	{id: "qsv", codec: "h264_qsv"},
	{id: "vaapi", codec: "h264_vaapi"},
	{id: "amf", codec: "h264_amf"},
}

// ResolveVaapiDevice returns VAAPI_DEVICE if set, otherwise the first readable /dev/dri/renderD* node, or the default path.
func ResolveVaapiDevice() string {
	if configured := strings.TrimSpace(os.Getenv("VAAPI_DEVICE")); configured != "" {
		return configured
	}
	devices := discoverRenderDevices()
	for _, dev := range devices {
		if isDeviceReadable(dev) {
			return dev
		}
	}
	if len(devices) > 0 {
		return devices[0]
	}
	return vaapiDevice
}

func discoverRenderDevices() []string {
	matches, err := filepath.Glob("/dev/dri/renderD*")
	if err != nil || len(matches) == 0 {
		return []string{}
	}
	sort.Strings(matches)
	return matches
}

func isDeviceReadable(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		f, err = os.Open(path)
		if err != nil {
			return false
		}
	}
	_ = f.Close()
	return true
}

func hasNvidiaDevice() bool {
	if _, err := os.Stat("/dev/nvidia0"); err == nil {
		return true
	}
	if _, err := os.Stat("/dev/nvidiactl"); err == nil {
		return true
	}
	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if exec.CommandContext(ctx, "nvidia-smi", "-L").Run() == nil {
			return true
		}
	}
	return false
}

func parseFFmpegVersion(output string) string {
	line := strings.SplitN(strings.TrimSpace(output), "\n", 2)[0]
	if idx := strings.Index(line, "ffmpeg version "); idx >= 0 {
		rest := line[idx+len("ffmpeg version "):]
		if sp := strings.IndexByte(rest, ' '); sp > 0 {
			return rest[:sp]
		}
		return strings.TrimSpace(rest)
	}
	return strings.TrimSpace(line)
}

func parseCompiledEncoders(output string) map[string]bool {
	compiled := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[0], "V") {
			compiled[fields[1]] = true
		}
	}
	return compiled
}

// ProbeCapabilities inspects ffmpeg, compiled video encoders, and GPU device nodes.
func ProbeCapabilities(ctx context.Context, ffmpegPath string) Capabilities {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	vaapiDevices := discoverRenderDevices()
	selectedVaapi := ResolveVaapiDevice()
	caps := Capabilities{
		VaapiDevices:       vaapiDevices,
		SelectedVaapi:      selectedVaapi,
		GPUs:               discoverGPUOptions(ctx, vaapiDevices),
		RecommendedHwAccel: "none",
	}

	resolvedBin, err := exec.LookPath(ffmpegPath)
	if err != nil {
		caps.Encoders = buildEncoderList(nil, vaapiDevices, false)
		return caps
	}
	caps.FFmpegAvailable = true

	verCtx, cancelVer := context.WithTimeout(ctx, 3*time.Second)
	defer cancelVer()
	if out, err := exec.CommandContext(verCtx, resolvedBin, "-version").Output(); err == nil {
		caps.FFmpegVersion = parseFFmpegVersion(string(out))
	}

	encCtx, cancelEnc := context.WithTimeout(ctx, 3*time.Second)
	defer cancelEnc()
	var compiled map[string]bool
	if out, err := exec.CommandContext(encCtx, resolvedBin, "-hide_banner", "-encoders").Output(); err == nil {
		compiled = parseCompiledEncoders(string(out))
	}

	nvidiaPresent := hasNvidiaDevice()
	caps.Encoders = buildEncoderList(compiled, vaapiDevices, nvidiaPresent)
	caps.RecommendedHwAccel = pickRecommended(caps.Encoders)
	return caps
}

func buildEncoderList(compiled map[string]bool, vaapiDevices []string, nvidiaPresent bool) []EncoderCapability {
	hasReadableDri := false
	for _, dev := range vaapiDevices {
		if isDeviceReadable(dev) {
			hasReadableDri = true
			break
		}
	}

	out := make([]EncoderCapability, 0, len(encoderCodecs))
	for _, item := range encoderCodecs {
		isCompiled := compiled != nil && compiled[item.codec]
		entry := EncoderCapability{
			ID:       item.id,
			Codec:    item.codec,
			Compiled: isCompiled,
		}
		switch item.id {
		case "none":
			entry.Available = isCompiled
			if !isCompiled {
				entry.Reason = "libx264 encoder not found in ffmpeg."
			}
		case "nvenc":
			if !isCompiled {
				entry.Reason = "h264_nvenc is not compiled in ffmpeg."
			} else if !nvidiaPresent {
				entry.Reason = "No NVIDIA GPU device detected (/dev/nvidia0 or nvidia-smi)."
			} else {
				entry.Available = true
			}
		case "qsv", "vaapi":
			if !isCompiled {
				entry.Reason = fmt.Sprintf("%s is not compiled in ffmpeg.", item.codec)
			} else if len(vaapiDevices) == 0 {
				entry.Reason = "No /dev/dri/renderD* device found. Pass through /dev/dri in Docker or Proxmox."
			} else if !hasReadableDri {
				entry.Reason = fmt.Sprintf("%s is not readable by the streamer user (add to video/render group).", vaapiDevices[0])
			} else {
				entry.Available = true
			}
		case "amf":
			if !isCompiled {
				entry.Reason = "h264_amf is not compiled in ffmpeg."
			} else if !hasReadableDri {
				entry.Reason = "No readable AMD render device (/dev/dri/renderD*)."
			} else {
				entry.Available = true
			}
		}
		out = append(out, entry)
	}
	return out
}

func pickRecommended(encoders []EncoderCapability) string {
	avail := make(map[string]bool, len(encoders))
	for _, enc := range encoders {
		avail[enc.ID] = enc.Available
	}
	for _, candidate := range []string{"nvenc", "qsv", "vaapi", "amf"} {
		if avail[candidate] {
			return candidate
		}
	}
	return "none"
}

// TestEncode runs a 1-second synthetic 720p H.264 encode to verify the chosen settings work end-to-end.
func TestEncode(ctx context.Context, ffmpegPath string, settings Settings) TestResult {
	resolved := settings.resolved()
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	start := time.Now()
	testCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	args := []string{"-hide_banner", "-loglevel", "error"}
	args = append(args, resolved.inputArgs()...)
	args = append(args, "-f", "lavfi", "-i", "testsrc=duration=1:size=1280x720:rate=24")
	if vf := resolved.videoFilter(0); vf != "" {
		args = append(args, "-vf", vf)
	}
	args = append(args, resolved.videoArgs()...)
	args = append(args, "-frames:v", "24", "-f", "null", "-")

	var stderr bytes.Buffer
	cmd := exec.CommandContext(testCtx, ffmpegPath, args...)
	cmd.Stderr = &stderr
	err := cmd.Run()
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return TestResult{OK: false, HWAccel: resolved.HWAccel, DurationMs: elapsed, Error: msg}
	}
	return TestResult{OK: true, HWAccel: resolved.HWAccel, DurationMs: elapsed}
}
