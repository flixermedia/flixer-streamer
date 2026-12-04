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

// GPUScheduler balances transcode jobs across all available GPUs using least-active-jobs
// with a round-robin tie-breaker. The zero value is ready for use.
type GPUScheduler struct {
	mu       sync.Mutex
	active   map[string]int
	cursor   int
	discover func(hwAccel string) []string
}

// Acquire assigns an available GPU to s for the duration of a transcode job and returns a release function.
// When allowedGPUs is non-empty, only matching GPU IDs are considered (falling back to all if none match).
func (g *GPUScheduler) Acquire(s Settings, allowedGPUs ...[]string) (Settings, func()) {
	resolved := s.resolved()
	if resolved.HWAccel != "nvenc" && resolved.HWAccel != "vaapi" {
		return s, func() {}
	}
	if resolved.HWAccel == "nvenc" && s.GPUIndex != nil {
		return s, func() {}
	}
	if resolved.HWAccel == "vaapi" && strings.TrimSpace(s.VAAPIDevice) != "" {
		return s, func() {}
	}

	discover := g.discover
	if discover == nil {
		discover = discoverGPUCandidates
	}
	candidates := discover(resolved.HWAccel)
	if len(candidates) == 0 {
		return s, func() {}
	}
	if len(allowedGPUs) > 0 && len(allowedGPUs[0]) > 0 {
		allowed := make(map[string]struct{}, len(allowedGPUs[0]))
		for _, id := range allowedGPUs[0] {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				allowed[trimmed] = struct{}{}
			}
		}
		var filtered []string
		for _, c := range candidates {
			if _, ok := allowed[c]; ok {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) > 0 {
			candidates = filtered
		}
	}

	key := g.pickAndIncrement(resolved.HWAccel, candidates)
	if resolved.HWAccel == "nvenc" {
		if idx, err := strconv.Atoi(key); err == nil {
			s.GPUIndex = &idx
		}
	} else {
		s.VAAPIDevice = key
	}

	return s, func() {
		g.release(resolved.HWAccel, key)
	}
}

func (g *GPUScheduler) pickAndIncrement(hwAccel string, candidates []string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		g.active = make(map[string]int)
	}

	bestIdx := 0
	bestCount := -1
	n := len(candidates)
	start := g.cursor % n
	for offset := 0; offset < n; offset++ {
		i := (start + offset) % n
		count := g.active[hwAccel+":"+candidates[i]]
		if bestCount == -1 || count < bestCount {
			bestCount = count
			bestIdx = i
		}
	}
	g.cursor = (bestIdx + 1) % n
	chosen := candidates[bestIdx]
	g.active[hwAccel+":"+chosen]++
	return chosen
}

func (g *GPUScheduler) release(hwAccel, key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		return
	}
	mapKey := hwAccel + ":" + key
	if g.active[mapKey] > 0 {
		g.active[mapKey]--
	}
}

func discoverGPUCandidates(hwAccel string) []string {
	switch hwAccel {
	case "nvenc":
		return discoverNvidiaGPUIndices()
	case "vaapi":
		if configured := strings.TrimSpace(os.Getenv("VAAPI_DEVICE")); configured != "" {
			return []string{configured}
		}
		devices := discoverRenderDevices()
		readable := make([]string, 0, len(devices))
		for _, dev := range devices {
			if isDeviceReadable(dev) {
				readable = append(readable, dev)
			}
		}
		return readable
	default:
		return nil
	}
}

func discoverNvidiaGPUIndices() []string {
	if smiPath, err := exec.LookPath("nvidia-smi"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, smiPath, "--query-gpu=index", "--format=csv,noheader,nounits").Output(); err == nil {
			var indices []string
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				trimmed := strings.TrimSpace(line)
				if _, err := strconv.Atoi(trimmed); err == nil {
					indices = append(indices, trimmed)
				}
			}
			if len(indices) > 0 {
				return indices
			}
		}
	}

	matches, err := filepath.Glob("/dev/nvidia[0-9]*")
	if err != nil || len(matches) == 0 {
		return nil
	}
	var nums []int
	for _, m := range matches {
		suffix := strings.TrimPrefix(filepath.Base(m), "nvidia")
		if n, err := strconv.Atoi(suffix); err == nil {
			nums = append(nums, n)
		}
	}
	sort.Ints(nums)
	indices := make([]string, 0, len(nums))
	for _, n := range nums {
		indices = append(indices, strconv.Itoa(n))
	}
	return indices
}

func discoverGPUOptions(ctx context.Context, vaapiDevices []string) []GPUDeviceOption {
	options := []GPUDeviceOption{}
	if smiPath, err := exec.LookPath("nvidia-smi"); err == nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		out, err := exec.CommandContext(probeCtx, smiPath, "--query-gpu=index,name", "--format=csv,noheader,nounits").Output()
		cancel()
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				parts := strings.SplitN(strings.TrimSpace(line), ",", 2)
				if len(parts) < 1 {
					continue
				}
				id := strings.TrimSpace(parts[0])
				if _, err := strconv.Atoi(id); err != nil {
					continue
				}
				name := "NVIDIA GPU " + id
				if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
					name = strings.TrimSpace(parts[1])
				}
				options = append(options, GPUDeviceOption{ID: id, Name: name, Vendor: "nvidia", HWAccel: "nvenc"})
			}
		}
	} else {
		for _, id := range discoverNvidiaGPUIndices() {
			options = append(options, GPUDeviceOption{ID: id, Name: "NVIDIA GPU " + id, Vendor: "nvidia", HWAccel: "nvenc"})
		}
	}

	for _, dev := range vaapiDevices {
		if !isDeviceReadable(dev) {
			continue
		}
		base := filepath.Base(dev)
		vendorHex := strings.ToLower(readTrimmedFile(filepath.Join("/sys/class/drm", base, "device", "vendor")))
		vendor := drmVendorName(vendorHex)
		name := base
		if vendor == "intel" {
			name = "Intel GPU (" + base + ")"
		} else if vendor == "amd" {
			name = "AMD GPU (" + base + ")"
		}
		options = append(options, GPUDeviceOption{ID: dev, Name: name, Vendor: vendor, HWAccel: "vaapi"})
	}
	return options
}
