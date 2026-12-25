package transcode

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The HDR samples must really carry their transfer, or the check ends before
// it asks the graphics card.
func TestHDRDecodeSamplesReachTheGraphicsCard(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-encoders").Output(); err != nil || !strings.Contains(string(out), "libx265") {
		t.Skip("ffmpeg has no libx265")
	}
	doviTool, _ := exec.LookPath("dovi_tool")
	v := core.StreamInfo{Codec: "hevc", Profile: "main 10", PixelFormat: "yuv420p10le", BitDepth: 10, Width: 1920, Height: 1080}
	dolby := func(compatibility int) core.StreamInfo {
		dv := v
		dv.DolbyVision, dv.DolbyVisionProfile, dv.DolbyVisionCompatibilityID = true, 8, compatibility
		return dv
	}
	hdr10, hlg := v, v
	hdr10.ColorTransfer, hlg.ColorTransfer = "smpte2084", "arib-std-b67"
	for _, tc := range []struct {
		name  string
		video core.StreamInfo
	}{{"SDR", v}, {"HDR10", hdr10}, {"HLG", hlg}, {"Dolby Vision 8.1", dolby(1)}, {"Dolby Vision 8.4", dolby(4)}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.video.DolbyVision && doviTool == "" {
				t.Skip("dovi_tool not installed")
			}
			c := newDecodeProbeCache(ExecRunner{}, ffmpeg, ffprobe, t.TempDir(), map[string]bool{"libx265": true})
			t.Cleanup(c.close)
			c.nonblocking, c.doviTool = true, doviTool
			// Beside viewers a check gets four times as long, enough for a slow machine.
			ok, reason := c.probe(context.WithValue(t.Context(), besideViewersKey{}, true), c.key(core.HWAccel{Name: AccelNVENC}, &tc.video))
			t.Logf("supported=%t reason=%q", ok, reason)
			// Without a card the answer is the card's refusal, not a fault of the sample.
			if !ok && !strings.HasPrefix(reason, decodeFailurePrefix) {
				t.Fatalf("the check never reached the card: %s", reason)
			}
		})
	}
}
