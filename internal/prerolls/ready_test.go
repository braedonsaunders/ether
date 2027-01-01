package prerolls

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

func readyClip() *core.MediaInfo {
	return &core.MediaInfo{Container: "mp4", Duration: 11 * time.Second, BitrateKbps: 9000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Profile: "High", Level: 41, Width: 1920, Height: 1080, FrameRate: 24, BitDepth: 8, PixelFormat: "yuv420p"},
		{Index: 1, Type: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000},
	}}
}

func TestVideoReadyMatchesConversionGuarantees(t *testing.T) {
	if !videoReady(readyClip()) || !audioReady(readyClip()) {
		t.Fatal("a clip in the target format is not ready")
	}
	rotated, interlaced := 90.0, true
	for name, change := range map[string]func(*core.MediaInfo, *core.StreamInfo){
		"hevc": func(_ *core.MediaInfo, v *core.StreamInfo) { v.Codec = "hevc" },
		"10 bit": func(_ *core.MediaInfo, v *core.StreamInfo) {
			v.Profile, v.PixelFormat, v.BitDepth = "High 10", "yuv420p10le", 10
		},
		"level 5.1":          func(_ *core.MediaInfo, v *core.StreamInfo) { v.Level = 51 },
		"unknown level":      func(_ *core.MediaInfo, v *core.StreamInfo) { v.Level = 0 },
		"4K":                 func(_ *core.MediaInfo, v *core.StreamInfo) { v.Width, v.Height = 3840, 2160 },
		"60 fps":             func(_ *core.MediaInfo, v *core.StreamInfo) { v.FrameRate = 60 },
		"variable rate":      func(_ *core.MediaInfo, v *core.StreamInfo) { v.VariableFrameRate = true },
		"interlaced":         func(_ *core.MediaInfo, v *core.StreamInfo) { v.ProbedInterlaced = &interlaced },
		"rotated":            func(_ *core.MediaInfo, v *core.StreamInfo) { v.Rotation = &rotated },
		"HDR":                func(_ *core.MediaInfo, v *core.StreamInfo) { v.ColorTransfer = "smpte2084" },
		"non-square pixels":  func(_ *core.MediaInfo, v *core.StreamInfo) { v.SampleAspectRatio = "4:3" },
		"too heavy":          func(i *core.MediaInfo, _ *core.StreamInfo) { i.BitrateKbps = 23000 },
		"unknown bitrate":    func(i *core.MediaInfo, _ *core.StreamInfo) { i.BitrateKbps = 0 },
		"in-band parameters": func(_ *core.MediaInfo, v *core.StreamInfo) { v.InBandParameterSets = true },
	} {
		info := readyClip()
		change(info, &info.Streams[0])
		if videoReady(info) {
			t.Errorf("%s: accepted for copying", name)
		}
		if args := convertArgs("in", "out", info); !slices.Contains(args, "libx264") {
			t.Errorf("%s: not converted: %v", name, args)
		}
	}
}

// probeClip is a small ffprobe reader: the facts videoReady needs.
func probeClip(ffprobe string) func(context.Context, string) (*core.MediaInfo, error) {
	return func(ctx context.Context, path string) (*core.MediaInfo, error) {
		b, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_streams", "-show_format", "-of", "json", path).Output()
		if err != nil {
			return nil, err
		}
		var out struct {
			Streams []struct {
				Type       string `json:"codec_type"`
				Codec      string `json:"codec_name"`
				Profile    string `json:"profile"`
				Level      int    `json:"level"`
				Width      int    `json:"width"`
				Height     int    `json:"height"`
				PixFmt     string `json:"pix_fmt"`
				Channels   int    `json:"channels"`
				SampleRate int    `json:"sample_rate,string"`
			} `json:"streams"`
			Format struct {
				Duration float64 `json:"duration,string"`
				BitRate  int     `json:"bit_rate,string"`
			} `json:"format"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, err
		}
		info := &core.MediaInfo{Duration: time.Duration(out.Format.Duration * float64(time.Second)), BitrateKbps: out.Format.BitRate / 1000}
		for i, s := range out.Streams {
			st := core.StreamInfo{Index: i, Type: s.Type, Codec: s.Codec, Profile: s.Profile, Level: s.Level, Width: s.Width, Height: s.Height,
				PixelFormat: s.PixFmt, Channels: s.Channels, SampleRate: s.SampleRate}
			if s.Type == "video" {
				st.FrameRate = 24
			}
			info.Streams = append(info.Streams, st)
		}
		return info, nil
	}
}

// With video encoding disabled, an upload already in the target format is
// published unchanged and plays; any other is refused with its own reason.
func TestReadyPrerollPlaysWithVideoEncodeDisabled(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	t.Setenv(operatorpolicy.DisableEnv, operatorpolicy.VideoEncode)
	policy, _, err := operatorpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx, work := context.Background(), t.TempDir()
	clip := func(name string, video ...string) string {
		t.Helper()
		path := filepath.Join(work, name)
		args := append([]string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24:duration=2",
			"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-ac", "2", "-c:a", "aac"}, video...)
		if out, err := exec.Command(ffmpeg, append(args, path)...).CombinedOutput(); err != nil {
			t.Skipf("make %s: %v: %s", name, err, out)
		}
		return path
	}
	good := clip("good.mp4", "-c:v", "libx264", "-profile:v", "high", "-level:v", "4.1", "-pix_fmt", "yuv420p")
	bad := clip("bad.mkv", "-c:v", "mpeg4")

	s, err := New(Options{DB: store.OpenTest(t), Dir: filepath.Join(t.TempDir(), "prerolls"),
		Converter: FFmpeg{OperatorPolicy: policy, Path: func() string { return ffmpeg }, ProbeFunc: probeClip(ffprobe)}})
	if err != nil {
		t.Fatal(err)
	}
	upload := func(path string) Preroll {
		t.Helper()
		p, err := s.Create(ctx, Input{Name: filepath.Base(path)})
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := s.Upload(ctx, p.ID, f); err != nil {
			t.Fatal(err)
		}
		if err := s.drain(ctx); err != nil {
			t.Fatal(err)
		}
		p, err = s.Get(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	hash := func(path string) string {
		t.Helper()
		out, err := exec.Command(ffmpeg, "-v", "error", "-i", path, "-map", "0:v:0", "-c", "copy", "-f", "md5", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}

	p := upload(good)
	if p.Video.State != StateReady {
		t.Fatalf("ready clip: %+v", p.Video)
	}
	published, _, err := s.Files(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hash(published) != hash(good) {
		t.Fatal("the picture was encoded again")
	}
	feature := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Night"}
	if _, ok := s.Pick(ctx, core.PrerollRequest{Viewer: &core.User{ID: 1}, Device: core.DeviceMobile, Feature: feature, At: time.Now()}); !ok {
		t.Fatal("the clip is not played before a film")
	}
	if p := upload(bad); p.Video.State != StateFailed || p.Video.Problem != ProblemNeedsConversion {
		t.Fatalf("clip that needs encoding: %+v", p.Video)
	}
}
