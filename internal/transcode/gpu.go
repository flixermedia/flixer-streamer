package transcode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GPUDeviceMetrics captures live utilization and thermal telemetry for a single GPU.
type GPUDeviceMetrics struct {
	Index          int      `json:"index"`
	Name           string   `json:"name"`
	Vendor         string   `json:"vendor"`
	UtilizationPct *float64 `json:"utilizationPct,omitempty"`
	EncoderPct     *float64 `json:"encoderPct,omitempty"`
	DecoderPct     *float64 `json:"decoderPct,omitempty"`
	MemoryUsedMB   *float64 `json:"memoryUsedMb,omitempty"`
	MemoryTotalMB  *float64 `json:"memoryTotalMb,omitempty"`
	TemperatureC   *float64 `json:"temperatureC,omitempty"`
}

// GPUStatus reports whether GPU transcoding is enabled and any collected GPU telemetry.
type GPUStatus struct {
	HWAccel   string             `json:"hwAccel"`
	Enabled   bool               `json:"enabled"`
	Available bool               `json:"available"`
	Reason    string             `json:"reason,omitempty"`
	Devices   []GPUDeviceMetrics `json:"devices"`
}

// GPUCollector samples GPU utilization with a short TTL cache so concurrent dashboard polls share one probe.
type GPUCollector struct {
	mu           sync.Mutex
	cachedAt     time.Time
	cachedAccel  string
	cachedStatus GPUStatus
}

const gpuCacheTTL = 1500 * time.Millisecond

// Collect returns GPU metrics for the configured hwAccel mode, caching results briefly.
func (c *GPUCollector) Collect(ctx context.Context, hwAccel string) GPUStatus {
	normalized := strings.TrimSpace(hwAccel)
	if !ValidHWAccel(normalized) {
		normalized = "none"
	}
	if normalized == "none" {
		return GPUStatus{
			HWAccel: "none",
			Enabled: false,
			Devices: []GPUDeviceMetrics{},
		}
	}

	c.mu.Lock()
	if c.cachedAccel == normalized && time.Since(c.cachedAt) < gpuCacheTTL {
		status := c.cachedStatus
		c.mu.Unlock()
		return status
	}
	c.mu.Unlock()

	status := collectGPUStatus(ctx, normalized, "/sys/class/drm")

	c.mu.Lock()
	c.cachedAccel = normalized
	c.cachedAt = time.Now()
	c.cachedStatus = status
	c.mu.Unlock()

	return status
}

func collectGPUStatus(ctx context.Context, hwAccel, drmRoot string) GPUStatus {
	switch hwAccel {
	case "nvenc":
		return collectNvidiaStatus(ctx)
	case "vaapi", "qsv", "amf":
		return collectDRMSysfsStatus(hwAccel, drmRoot)
	default:
		return GPUStatus{HWAccel: hwAccel, Enabled: false, Devices: []GPUDeviceMetrics{}}
	}
}

func collectNvidiaStatus(ctx context.Context) GPUStatus {
	smiPath, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return GPUStatus{
			HWAccel:   "nvenc",
			Enabled:   true,
			Available: false,
			Reason:    "nvidia-smi is not available in the streamer container (enable the 'utility' NVIDIA driver capability)",
			Devices:   []GPUDeviceMetrics{},
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	out, err := exec.CommandContext(
		probeCtx,
		smiPath,
		"--query-gpu=index,name,utilization.gpu,utilization.encoder,utilization.decoder,memory.used,memory.total,temperature.gpu",
		"--format=csv,noheader,nounits",
	).Output()
	if err != nil {
		return GPUStatus{
			HWAccel:   "nvenc",
			Enabled:   true,
			Available: false,
			Reason:    "nvidia-smi failed to query GPU utilization",
			Devices:   []GPUDeviceMetrics{},
		}
	}

	devices := parseNvidiaSMIOutput(string(out))
	if len(devices) == 0 {
		return GPUStatus{
			HWAccel:   "nvenc",
			Enabled:   true,
			Available: false,
			Reason:    "No NVIDIA GPUs reported by nvidia-smi",
			Devices:   []GPUDeviceMetrics{},
		}
	}

	return GPUStatus{
		HWAccel:   "nvenc",
		Enabled:   true,
		Available: true,
		Devices:   devices,
	}
}

func parseNvidiaSMIOutput(output string) []GPUDeviceMetrics {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	devices := make([]GPUDeviceMetrics, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 8 {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			idx = len(devices)
		}
		name := strings.TrimSpace(parts[1])
		if name == "" {
			name = "NVIDIA GPU"
		}
		devices = append(devices, GPUDeviceMetrics{
			Index:          idx,
			Name:           name,
			Vendor:         "nvidia",
			UtilizationPct: parseOptionalFloat(parts[2]),
			EncoderPct:     parseOptionalFloat(parts[3]),
			DecoderPct:     parseOptionalFloat(parts[4]),
			MemoryUsedMB:   parseOptionalFloat(parts[5]),
			MemoryTotalMB:  parseOptionalFloat(parts[6]),
			TemperatureC:   parseOptionalFloat(parts[7]),
		})
	}
	return devices
}

func collectDRMSysfsStatus(hwAccel, drmRoot string) GPUStatus {
	cards, err := filepath.Glob(filepath.Join(drmRoot, "card[0-9]*"))
	if err != nil || len(cards) == 0 {
		return GPUStatus{
			HWAccel:   hwAccel,
			Enabled:   true,
			Available: false,
			Reason:    "No DRM GPU devices found under /sys/class/drm",
			Devices:   []GPUDeviceMetrics{},
		}
	}
	sort.Strings(cards)

	devices := make([]GPUDeviceMetrics, 0, len(cards))
	for _, cardPath := range cards {
		base := filepath.Base(cardPath)
		if strings.Contains(base, "-") {
			// Skip connector entries like card0-HDMI-A-1.
			continue
		}
		devDir := filepath.Join(cardPath, "device")
		vendorHex := strings.ToLower(readTrimmedFile(filepath.Join(devDir, "vendor")))
		vendor := drmVendorName(vendorHex)

		util := readOptionalFloatFile(filepath.Join(devDir, "gpu_busy_percent"))
		if util == nil {
			util = readOptionalFloatFile(filepath.Join(cardPath, "gt_busy_percent"))
		}
		memUsedBytes := readOptionalFloatFile(filepath.Join(devDir, "mem_info_vram_used"))
		memTotalBytes := readOptionalFloatFile(filepath.Join(devDir, "mem_info_vram_total"))
		var memUsedMB, memTotalMB *float64
		if memUsedBytes != nil {
			v := *memUsedBytes / (1024 * 1024)
			memUsedMB = &v
		}
		if memTotalBytes != nil {
			v := *memTotalBytes / (1024 * 1024)
			memTotalMB = &v
		}
		tempC := readDRMTempC(devDir)

		if util == nil && memUsedMB == nil && memTotalMB == nil && tempC == nil {
			continue
		}

		idx := len(devices)
		if parsed, err := strconv.Atoi(strings.TrimPrefix(base, "card")); err == nil {
			idx = parsed
		}

		name := strings.ToUpper(vendor) + " GPU"
		if vendor == "intel" {
			name = "Intel GPU"
		} else if vendor == "amd" {
			name = "AMD GPU"
		} else if vendor == "unknown" {
			name = "GPU " + base
		}

		devices = append(devices, GPUDeviceMetrics{
			Index:          idx,
			Name:           name,
			Vendor:         vendor,
			UtilizationPct: util,
			MemoryUsedMB:   memUsedMB,
			MemoryTotalMB:  memTotalMB,
			TemperatureC:   tempC,
		})
	}

	if len(devices) == 0 {
		return GPUStatus{
			HWAccel:   hwAccel,
			Enabled:   true,
			Available: false,
			Reason:    "GPU utilization telemetry is not exposed by the host driver",
			Devices:   []GPUDeviceMetrics{},
		}
	}

	return GPUStatus{
		HWAccel:   hwAccel,
		Enabled:   true,
		Available: true,
		Devices:   devices,
	}
}

func drmVendorName(vendorHex string) string {
	switch vendorHex {
	case "0x8086":
		return "intel"
	case "0x1002":
		return "amd"
	case "0x10de":
		return "nvidia"
	default:
		return "unknown"
	}
}

func readDRMTempC(devDir string) *float64 {
	matches, err := filepath.Glob(filepath.Join(devDir, "hwmon", "hwmon*", "temp1_input"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)
	milli := readOptionalFloatFile(matches[0])
	if milli == nil {
		return nil
	}
	c := *milli / 1000.0
	return &c
}

func readTrimmedFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readOptionalFloatFile(path string) *float64 {
	raw := readTrimmedFile(path)
	if raw == "" {
		return nil
	}
	return parseOptionalFloat(raw)
}

func parseOptionalFloat(raw string) *float64 {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "[") || strings.EqualFold(s, "N/A") {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}
