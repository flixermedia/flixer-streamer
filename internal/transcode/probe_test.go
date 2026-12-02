package transcode

import "testing"

func TestParseFFmpegVersion(t *testing.T) {
	raw := "ffmpeg version 7.1.1-1ubuntu1 Copyright (c) 2000-2024 the FFmpeg developers\nbuilt with gcc 14"
	if got := parseFFmpegVersion(raw); got != "7.1.1-1ubuntu1" {
		t.Fatalf("parseFFmpegVersion = %q, want 7.1.1-1ubuntu1", got)
	}
}

func TestParseCompiledEncoders(t *testing.T) {
	raw := `Encoders:
 V..... libx264              libx264 H.264 / AVC / MPEG-4 AVC / MPEG-4 part 10
 V....D h264_vaapi           H.264/AVC (VAAPI)
 A..... aac                  AAC (Advanced Audio Coding)
`
	compiled := parseCompiledEncoders(raw)
	if !compiled["libx264"] || !compiled["h264_vaapi"] {
		t.Fatalf("expected libx264 and h264_vaapi to be parsed, got %v", compiled)
	}
	if compiled["aac"] {
		t.Fatalf("did not expect audio encoder aac in video map")
	}
}

func TestBuildEncoderListWithoutHardwareDevices(t *testing.T) {
	compiled := map[string]bool{
		"libx264":    true,
		"h264_nvenc": true,
		"h264_qsv":   true,
		"h264_vaapi": true,
	}
	list := buildEncoderList(compiled, nil, false)
	byID := map[string]EncoderCapability{}
	for _, entry := range list {
		byID[entry.ID] = entry
	}
	if !byID["none"].Available {
		t.Fatalf("expected libx264 (none) to be available")
	}
	if byID["nvenc"].Available || byID["nvenc"].Reason == "" {
		t.Fatalf("expected nvenc unavailable with reason, got %+v", byID["nvenc"])
	}
	if byID["vaapi"].Available || byID["vaapi"].Reason == "" {
		t.Fatalf("expected vaapi unavailable with reason, got %+v", byID["vaapi"])
	}
	if rec := pickRecommended(list); rec != "none" {
		t.Fatalf("recommended = %q, want none", rec)
	}
}
