package transcode

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// quietCredits makes a film of 30 seconds with 30 seconds of credits on black, and
// gives it a keyframe index that stops where the credits begin. So few bytes follow the
// last entry that the film looks as if it were over there.
func (e *realEnv) quietCredits(t *testing.T) core.MediaInfo {
	t.Helper()
	e.runGen(t, "credits.mkv", []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=30[film];color=black:size=640x360:rate=24:duration=30[credits];[film][credits]concat",
		"-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000",
		"-t", "60", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-c:a", "aac",
		"-max_interleave_delta", "0", e.dir + "/credits.mkv"})
	info, err := e.m.Probe(t.Context(), e.url("credits.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	info.Keyframes = slices.DeleteFunc(e.keyframeIndex(t, "credits.mkv"), func(k core.KeyframePoint) bool { return k.Time > 30*time.Second })
	return *info
}

// An index that stops early in front of long, quiet credits is taken for the end of the
// film. The credits play all the same, also after a jump into them.
func TestIntegrationQuietCreditsBehindAShortIndex(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	info := e.quietCredits(t)
	for _, container := range []string{ContainerMatroska, ContainerFMP4, ContainerMPEGTS} {
		for _, from := range []float64{0, 36, 48} {
			label := container + map[float64]string{0: "-through", 36: "-jump", 48: "-far-jump"}[from]
			t.Run(label, func(t *testing.T) {
				hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: label, InputURL: e.url("credits.mkv"), Info: info,
					Decision: core.Decision{Kind: core.DecisionRemux, Container: container, VideoCopy: true, AudioCopy: true, AudioStream: 1}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { hs.Close() })
				s := hs.(*Session)
				s.mu.Lock()
				last := s.lastMediaSegLocked()
				s.mu.Unlock()
				starts := planStarts(t, hs, 0)
				if last < 0 || starts[last] > 30 {
					t.Fatalf("the film is taken to end in segment %d of %v; this test needs it to at 30 s", last, starts)
				}
				fetch(t, hs, 0)
				first := slices.IndexFunc(starts, func(at float64) bool { return at >= from })
				e.checkSegments(t, hs, container, starts, first, len(starts)-1, label)
			})
		}
	}
}
