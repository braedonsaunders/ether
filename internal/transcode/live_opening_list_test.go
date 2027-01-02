package transcode

import (
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A provider sends 20 seconds at once and ffmpeg is through with them before Ether looks
// again. The list still names every segment. With only the last twelve in it the run ended
// as unusable, and the player got two breaks right after its start.
func TestTheOpeningListNamesEverySegmentOfABurst(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	for _, tc := range []struct {
		name, frames string
		container    string
		convert      bool
	}{
		{"every 0.5 s", "12", ContainerMPEGTS, false},
		{"every 0.5 s in fMP4", "12", ContainerFMP4, false},
		{"every 1 s", "25", ContainerMPEGTS, false},
		{"every 2 s", "50", ContainerMPEGTS, false},
		{"converted", "50", ContainerMPEGTS, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := filepath.Join(t.TempDir(), "burst.ts")
			if out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=64x64:rate=25:duration=20",
				"-c:v", "libx264", "-preset", "ultrafast", "-g", tc.frames, "-keyint_min", tc.frames, "-sc_threshold", "0", "-f", "mpegts", src).CombinedOutput(); err != nil {
				t.Skipf("this ffmpeg can't make the stream: %v %s", err, out)
			}
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 64, Height: 64, FrameRate: 25}}}
			dec := core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioStream: -1, Container: tc.container}
			if tc.convert {
				dec = core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", BitrateKbps: 500, AudioStream: -1, Container: tc.container}
			}
			s := baseSpec(info, dec)
			s.Input, s.Dir, s.Start, s.StartSeg, s.SegDur = src, t.TempDir(), 0, 0, 2*time.Second
			s.LiveInput, s.LiveKeyframeOpening = true, true
			cmd := exec.CommandContext(t.Context(), ffmpeg, buildArgs(s)...)
			cmd.Dir = s.Dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			p, err := readFFmpegPlaylist(filepath.Join(s.Dir, s.Playlist), true)
			if err != nil || len(p.segments) == 0 {
				t.Fatalf("%d segments, %v", len(p.segments), err)
			}
			if p.segments[0] != 0 {
				t.Fatalf("the list begins with segment %d of %d", p.segments[0], p.segments[len(p.segments)-1]+1)
			}
			var lengths []time.Duration
			for _, e := range p.entries {
				lengths = append(lengths, e.dur.Round(100*time.Millisecond))
			}
			t.Logf("%d segments: %v", len(p.segments), lengths)
		})
	}
}
