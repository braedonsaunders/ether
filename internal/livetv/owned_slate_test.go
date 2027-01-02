package livetv

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The screen that stands in for a silent provider has the fields of the channel
// around it. A TV's decoder can stop for good at whole pictures between fields.
func TestTheStandInHasTheChannelsFields(t *testing.T) {
	t.Parallel()
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg absent")
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe absent")
	}
	m, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: t.TempDir()}, nil, transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s := testService(t, Options{Transcoder: m})
	c := Channel{ID: "sport", Name: "Sport", Number: "1"}
	for _, tc := range []struct {
		name  string
		order string
		fps   float64
		copy  bool
		want  string
		rate  string
	}{
		{"1080i50 copied", "tt", 25, true, "tt", "25/1"},
		{"1080i50 told by the field", "tt", 50, true, "tt", "25/1"},
		{"bottom field first", "bb", 25, true, "bb", "25/1"},
		{"1080i50 converted", "tt", 25, false, "progressive", "25/1"},
		{"720p50", "progressive", 50, true, "progressive", "50/1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{
				{Type: "video", Codec: "h264", Width: 640, Height: 360, FrameRate: tc.fps, FieldOrder: tc.order, Interlaced: tc.order != "progressive"},
				{Type: "audio", Index: 1, Codec: "aac", Channels: 2, SampleRate: 48000}}}
			tl := newOwnedTimeline("sport", s.logger(), nil, 0, nil)
			tl.setHint(slateProfileFromInfo(c.ID, &info, "ts"))
			tl.setPicture(info, core.Decision{VideoCopy: tc.copy})
			tl.mu.Lock()
			profile := tl.slateProfileLocked()
			tl.mu.Unlock()
			clip, err := s.encodeSlate(t.Context(), c, profile)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "slate.ts")
			if err := os.WriteFile(file, clip.data, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(fp, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=field_order,avg_frame_rate", "-of", "json", file).Output()
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Streams []struct {
					Order string `json:"field_order"`
					Rate  string `json:"avg_frame_rate"`
				}
			}
			if err := json.Unmarshal(out, &got); err != nil || len(got.Streams) != 1 {
				t.Fatalf("%s: %v", out, err)
			}
			if v := got.Streams[0]; v.Order != tc.want || v.Rate != tc.rate {
				t.Errorf("the stand-in is %s at %s, want %s at %s", v.Order, v.Rate, tc.want, tc.rate)
			}
		})
	}
}
