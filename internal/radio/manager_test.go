package radio

import (
	"strings"
	"testing"
)

func TestBuildDecoderArgsIncludesCrossfadeAndDJVoiceVolume(t *testing.T) {
	args, fadeBytes := buildDecoderArgs("/media/music/song.mp3", "/tmp/tail.pcm", "/tmp/dj.mp3", pcmBytesPerSecond*4, NextInstruction{
		CrossfadeSeconds: 4,
		DuckingVolume:    0.18,
		DJVoiceVolume:    1.45,
		Track: &TrackInstruction{
			ID:                 "t1",
			StartOffsetSeconds: 0,
		},
		DJBreak: &DJBreakInstruction{
			DurationMs: 3500,
		},
	})
	if fadeBytes != pcmBytesPerSecond*4 {
		t.Fatalf("unexpected fadeBytes=%d", fadeBytes)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "acrossfade=d=3.60") {
		t.Fatalf("expected acrossfade in %q", joined)
	}
	if !strings.Contains(joined, "volume=1.45,adelay=1900|1900[dj]") {
		t.Fatalf("expected dj volume 1.45 and adelay in %q", joined)
	}
	if !strings.Contains(joined, "[ducked][dj]amix=inputs=2") {
		t.Fatalf("expected amix in %q", joined)
	}
}
