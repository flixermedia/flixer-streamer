package transcode

import "testing"

func TestGPUSchedulerBalancesAndReleasesNVENC(t *testing.T) {
	s := &GPUScheduler{
		discover: func(hwAccel string) []string {
			if hwAccel == "nvenc" {
				return []string{"0", "1"}
			}
			return nil
		},
	}

	s1, rel1 := s.Acquire(Settings{HWAccel: "nvenc"})
	if s1.GPUIndex == nil || *s1.GPUIndex != 0 {
		t.Fatalf("expected first job on GPU 0, got %v", s1.GPUIndex)
	}
	s2, rel2 := s.Acquire(Settings{HWAccel: "nvenc"})
	if s2.GPUIndex == nil || *s2.GPUIndex != 1 {
		t.Fatalf("expected second job on GPU 1, got %v", s2.GPUIndex)
	}

	// Release GPU 0; the third job should prefer idle GPU 0 over busy GPU 1.
	rel1()
	s3, rel3 := s.Acquire(Settings{HWAccel: "nvenc"})
	if s3.GPUIndex == nil || *s3.GPUIndex != 0 {
		t.Fatalf("expected third job on idle GPU 0, got %v", s3.GPUIndex)
	}
	rel2()
	rel3()
}

func TestGPUSchedulerBalancesVAAPIDevices(t *testing.T) {
	s := &GPUScheduler{
		discover: func(hwAccel string) []string {
			if hwAccel == "vaapi" {
				return []string{"/dev/dri/renderD128", "/dev/dri/renderD129"}
			}
			return nil
		},
	}

	s1, rel1 := s.Acquire(Settings{HWAccel: "vaapi"})
	s2, rel2 := s.Acquire(Settings{HWAccel: "vaapi"})
	defer rel1()
	defer rel2()

	if s1.VAAPIDevice != "/dev/dri/renderD128" || s2.VAAPIDevice != "/dev/dri/renderD129" {
		t.Fatalf("expected distinct VAAPI devices, got %q and %q", s1.VAAPIDevice, s2.VAAPIDevice)
	}
}

func TestGPUSchedulerRespectsAllowedGPUs(t *testing.T) {
	s := &GPUScheduler{
		discover: func(hwAccel string) []string {
			if hwAccel == "nvenc" {
				return []string{"0", "1"}
			}
			return nil
		},
	}

	s1, rel1 := s.Acquire(Settings{HWAccel: "nvenc"}, []string{"1"})
	s2, rel2 := s.Acquire(Settings{HWAccel: "nvenc"}, []string{"1"})
	defer rel1()
	defer rel2()

	if s1.GPUIndex == nil || *s1.GPUIndex != 1 || s2.GPUIndex == nil || *s2.GPUIndex != 1 {
		t.Fatalf("expected both jobs on allowed GPU 1, got %v and %v", s1.GPUIndex, s2.GPUIndex)
	}
}
