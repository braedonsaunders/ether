package transcode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// lateSubtitle makes a 50s film whose subtitle track ends at 80s, so the
// container declares 80s.
func (e *realEnv) lateSubtitle(t *testing.T) core.MediaInfo {
	t.Helper()
	e.gen(t, "film.mkv", 50, "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-c:a", "aac")
	srt := filepath.Join(e.dir, "late.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:10,000 --> 00:01:20,000\nlate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := mediaproc.CommandContext(t.Context(), time.Minute, e.ffmpeg, "-v", "error", "-y", "-i", filepath.Join(e.dir, "film.mkv"), "-i", srt,
		"-map", "0", "-map", "1", "-c", "copy", filepath.Join(e.dir, "late.mkv")).CombinedOutput(); err != nil {
		t.Fatalf("mux: %v %s", err, out)
	}
	info, err := e.m.Probe(t.Context(), e.url("late.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Duration < 79*time.Second {
		t.Fatalf("declared duration %s, want 80s", info.Duration)
	}
	info.Keyframes = e.keyframeIndex(t, "late.mkv")
	return *info
}

// A player that reaches the end of the film, or resumes past it, has to get
// every segment the playlist still lists. It stalled on a 502 there.
func TestIntegrationSourceEndsBeforeDeclaredDuration(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection(), WithBuffering(4*time.Second, 0, 0))
	info := e.lateSubtitle(t)
	remux := func(container string) core.Decision {
		return core.Decision{Kind: core.DecisionRemux, Container: container, VideoCopy: true, AudioCopy: true, AudioStream: 1}
	}
	for _, tc := range []struct {
		name string
		d    core.Decision
	}{
		{"mkv", remux(ContainerMatroska)}, {"fmp4", remux(ContainerFMP4)}, {"mpegts", remux(ContainerMPEGTS)},
	} {
		start := func(t *testing.T, id string) (core.HLSSession, []float64) {
			t.Helper()
			hs, err := e.m.StartHLS(context.Background(), core.HLSRequest{SessionID: id, InputURL: e.url("late.mkv"), Info: info, Decision: tc.d})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { hs.Close() })
			return hs, planStarts(t, hs, 0)
		}
		t.Run(tc.name+"/through", func(t *testing.T) {
			hs, starts := start(t, tc.name+"-through")
			for n := range len(starts) - 1 {
				fetch(t, hs, n)
			}
		})
		for _, at := range []float64{52, 64, 76} {
			t.Run(tc.name+"/seek", func(t *testing.T) {
				hs, starts := start(t, tc.name+"-seek")
				if hasInitSegment(tc.d.Container) {
					fetch(t, hs, InitSegment)
				}
				fetch(t, hs, 0)
				for n := range len(starts) - 1 {
					if starts[n] >= at {
						fetch(t, hs, n)
					}
				}
			})
		}
	}
}

func TestLastMediaSegNeedsACompleteIndex(t *testing.T) {
	info := core.MediaInfo{Container: "mkv", Size: 50_000_000, Duration: 80 * time.Second}
	for at := time.Duration(0); at < 50*time.Second; at += 2 * time.Second {
		info.Keyframes = append(info.Keyframes, core.KeyframePoint{Offset: int64(at/time.Second) * 1_000_000, Time: at})
	}
	for _, tc := range []struct {
		name     string
		points   int
		duration time.Duration
		want     time.Duration // start of the segment, negative for none
	}{
		{"ends early", len(info.Keyframes), 80 * time.Second, 48 * time.Second},
		{"index stops early", len(info.Keyframes) / 3, 80 * time.Second, -1},
		{"duration is right", len(info.Keyframes), 50 * time.Second, -1},
		{"no index", 0, 80 * time.Second, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := info
			in.Keyframes, in.Duration = info.Keyframes[:tc.points], tc.duration
			var cuts []time.Duration
			for at := time.Duration(0); at < tc.duration; at += 4 * time.Second {
				cuts = append(cuts, at)
			}
			s := &Session{info: in, total: len(cuts), plan: &Timeline{keyframed: true, starts: cuts, durs: make([]time.Duration, len(cuts))}}
			got := s.lastMediaSegLocked()
			if tc.want < 0 && got != -1 || tc.want >= 0 && (got < 0 || cuts[got] != tc.want) {
				t.Fatalf("last media segment %d, want start %s", got, tc.want)
			}
		})
	}
}
