package transcode

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseNvidiaSMIOutput(t *testing.T) {
	raw := "0, Quadro P600, 34, 18, 5, 420, 2048, 56\n1, Quadro P600, 0, [N/A], 0, 3, 2048, 41\n"
	devices := parseNvidiaSMIOutput(raw)
	if len(devices) != 2 {
		t.Fatalf("expected 2 devices, got %d", len(devices))
	}
	if devices[0].Name != "Quadro P600" || devices[0].Vendor != "nvidia" {
		t.Fatalf("unexpected device[0]: %+v", devices[0])
	}
	if devices[0].UtilizationPct == nil || *devices[0].UtilizationPct != 34 {
		t.Fatalf("expected util 34, got %v", devices[0].UtilizationPct)
	}
	if devices[0].EncoderPct == nil || *devices[0].EncoderPct != 18 {
		t.Fatalf("expected encoder 18, got %v", devices[0].EncoderPct)
	}
	if devices[0].MemoryUsedMB == nil || *devices[0].MemoryUsedMB != 420 || devices[0].MemoryTotalMB == nil || *devices[0].MemoryTotalMB != 2048 {
		t.Fatalf("unexpected memory: used=%v total=%v", devices[0].MemoryUsedMB, devices[0].MemoryTotalMB)
	}
	if devices[1].EncoderPct != nil {
		t.Fatalf("expected nil encoderPct for [N/A], got %v", *devices[1].EncoderPct)
	}
}

func TestCollectDRMSysfsStatus(t *testing.T) {
	root := t.TempDir()
	cardDev := filepath.Join(root, "card0", "device")
	hwmonDir := filepath.Join(cardDev, "hwmon", "hwmon0")
	if err := os.MkdirAll(hwmonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "card0-HDMI-A-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(cardDev, "vendor"), []byte("0x1002\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cardDev, "gpu_busy_percent"), []byte("62\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cardDev, "mem_info_vram_used"), []byte("536870912\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cardDev, "mem_info_vram_total"), []byte("2147483648\n"), 0o644)
	_ = os.WriteFile(filepath.Join(hwmonDir, "temp1_input"), []byte("54000\n"), 0o644)

	status := collectDRMSysfsStatus("vaapi", root)
	if !status.Enabled || !status.Available || len(status.Devices) != 1 {
		t.Fatalf("unexpected status: %+v", status)
	}
	dev := status.Devices[0]
	if dev.Vendor != "amd" || dev.Name != "AMD GPU" {
		t.Fatalf("unexpected vendor/name: %+v", dev)
	}
	if dev.UtilizationPct == nil || *dev.UtilizationPct != 62 {
		t.Fatalf("unexpected util: %v", dev.UtilizationPct)
	}
	if dev.MemoryUsedMB == nil || *dev.MemoryUsedMB != 512 || dev.MemoryTotalMB == nil || *dev.MemoryTotalMB != 2048 {
		t.Fatalf("unexpected vram: used=%v total=%v", dev.MemoryUsedMB, dev.MemoryTotalMB)
	}
	if dev.TemperatureC == nil || *dev.TemperatureC != 54 {
		t.Fatalf("unexpected temp: %v", dev.TemperatureC)
	}
}

func TestGPUCollectorDisabledWhenNone(t *testing.T) {
	var c GPUCollector
	status := c.Collect(t.Context(), "none")
	if status.Enabled || status.Available || status.HWAccel != "none" || len(status.Devices) != 0 {
		t.Fatalf("unexpected status for none: %+v", status)
	}
}
