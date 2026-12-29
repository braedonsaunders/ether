package transcode

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Both writers cut a copied channel at half the length, so that no keyframe is passed
// over. The 4K HEVC picture has a target with room for that and keeps the whole length.
func TestOnlyACopied4KHEVCChannelIsCutAtTheWholeLength(t *testing.T) {
	for name, tc := range map[string]struct {
		codec string
		w, h  int
		cut   string
	}{
		"HEVC 2160p":  {"hevc", 3840, 2160, secs(2 * time.Second)},
		"H.264 2160p": {"h264", 3840, 2160, secs(time.Second)},
		"HEVC 1080p":  {"hevc", 1920, 1080, secs(time.Second)},
		"unknown":     {"hevc", 0, 0, secs(time.Second)},
	} {
		info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: tc.codec, Width: tc.w, Height: tc.h}}}
		s := baseSpec(info, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioStream: -1, Container: ContainerFMP4})
		s.LiveInput, s.LiveKeyframeOpening, s.SegDur, s.Dir = true, true, 2*time.Second, t.TempDir()
		for flag, args := range map[string][]string{"-hls_time": hlsMuxArgs(s), "-segment_time": relayCopyMuxArgs(s)} {
			i := slices.Index(args, flag)
			if i < 0 || args[i+1] != tc.cut {
				t.Errorf("%s: %s %v, want %s", name, flag, args[max(i, 0):max(i, 0)+2], tc.cut)
			}
		}
	}
}
