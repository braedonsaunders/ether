package sessions

import (
	"context"
	"io"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestMediaBrowserBitrateOnlySize(t *testing.T) {
	for _, tc := range []struct {
		name, protocol      string
		kbps, width, height int
		menu, pinned        bool
	}{
		{"automatic", "jellyfin", 80000, 0, 0, false, false},
		{"automatic Emby", "emby", 80000, 0, 0, false, false},
		{"8 Mbps", "jellyfin", 8000, 0, 0, false, false},
		{"height", "jellyfin", 80000, 0, 1080, false, false},
		{"width", "jellyfin", 80000, 1920, 0, false, false},
		{"Infuse", "jellyfin", 80000, 0, 0, true, true},
		{"Vela", "vela", 80000, 0, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mediaBrowserEncode(t, tc.protocol, tc.kbps, tc.width, tc.height, tc.menu)
			if got.QualityPinned != tc.pinned || !got.Decision.ToneMap || got.Decision.BitrateKbps > tc.kbps || (tc.kbps == 8000 || tc.width > 0 || tc.height > 0) && got.Decision.MaxHeight != 1080 {
				t.Fatalf("pinned %t, %dp, %d kbps, tone %t", got.QualityPinned, got.Decision.MaxHeight, got.Decision.BitrateKbps, got.Decision.ToneMap)
			}
		})
	}
}

func mediaBrowserEncode(t *testing.T, protocol string, kbps, width, height int, menu bool) core.HLSRequest {
	t.Helper()
	info := capUHD
	info.Streams = append([]core.StreamInfo(nil), info.Streams...)
	info.BitrateKbps = 26000
	info.Streams[0].ColorTransfer = "smpte2084"
	info.Streams[0].BitDepth = 10
	b, tcoder := capBrokerWithMedia(t, info, 0, false)
	req := capRequest(kbps*1000, 0, 0)
	req.Protocol = frontend.Protocol(protocol)
	req.Caps.ExplicitMaxBitrate = true
	req.Caps.VideoCodecs = []string{"h264"}
	req.Intent.OriginalPlayback = nil
	req.Intent.Options.QualityPinned = true
	req.Intent.Options.UserSelectedQuality = menu
	req.Intent.Options.EncodeMaxWidth, req.Intent.Options.EncodeMaxHeight = width, height
	plan, err := b.Plan(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := b.Open(t.Context(), frontend.OpenRequest{Protocol: req.Protocol, Viewer: req.Viewer, Device: req.Device, PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.StartStream(t.Context(), frontend.SessionAccess{Protocol: req.Protocol, Viewer: req.Viewer, Device: req.Device}, opened.ID, frontend.StreamRequest{Format: frontend.StreamHLS, Continuous: true})
	if err != nil {
		t.Fatal(err)
	}
	return tcoder.last
}

// Exercise the real ladder without opening a media file or starting a converter.
type lazyFilmRunner struct{}

func (lazyFilmRunner) Start(transcode.Command) (transcode.Process, error) { return nil, os.ErrInvalid }
func (lazyFilmRunner) Run(_ context.Context, cmd transcode.Command) error {
	if cmd.Stdout != nil && slices.Contains(cmd.Args, "-encoders") {
		_, err := io.WriteString(cmd.Stdout, " ------\n V....D libx264 H.264\n A....D aac AAC\n")
		return err
	}
	if cmd.Stdout != nil && slices.Contains(cmd.Args, "-filters") {
		_, err := io.WriteString(cmd.Stdout, " ... tonemapx V->V Tone mapping\n")
		return err
	}
	return nil
}

func TestMediaBrowserBitrateOpeningSize(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                               string
		threads, kbps, width, height, want int
	}{
		{"Off", 4, 80000, 0, 0, 720},
		{"Off UHD profile", 4, 80000, 3840, 2160, 720},
		{"Off low budget", 4, 8000, 0, 0, 720},
		{"Off weak", 2, 8000, 0, 0, 720},
		{"eight", 8, 80000, 0, 0, 1080},
		{"twelve", 12, 80000, 0, 0, 1080},
		{"fast", 16, 80000, 0, 0, 2160},
		{"fast low budget", 16, 8000, 0, 0, 1080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(tc.threads))
			req := mediaBrowserEncode(t, "jellyfin", tc.kbps, tc.width, tc.height, false)
			m, err := transcode.New(config.Transcode{HWAccel: "none", FFmpegPath: exe, FFprobePath: exe, TempDir: t.TempDir()}, slog.New(slog.DiscardHandler), transcode.WithRunner(lazyFilmRunner{}), transcode.WithoutHWDetection())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			req.LazyStart, req.TryUnmeasuredSoftware = true, true
			hs, err := m.StartHLS(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			r := hs.(core.HLSLadderSession).Rungs()[0]
			if r.Height != tc.want || r.VideoBitrate > tc.kbps*1000 {
				t.Fatalf("published %+v", r)
			}
		})
	}
}

func TestMediaBrowserBitrateKeepsCopy(t *testing.T) {
	b, tc := capBrokerWithMedia(t, capUHD, 0, false)
	b.deps.Playback = measuredClientPlayback{b.deps.Playback.(*sourceTrackPlayback), 5000}
	req := capRequest(80000000, 0, 0)
	req.Protocol = "jellyfin"
	req.Caps.ExplicitMaxBitrate = true
	req.Intent.OriginalPlayback = nil
	req.Intent.ViewerPlay, req.Intent.AdaptiveHLS, req.Intent.Options.QualityPinned = true, true, true
	plan, err := b.Plan(t.Context(), req)
	if err != nil || !plan.Decision.VideoCopy {
		t.Fatalf("plan %+v: %v", plan.Decision, err)
	}
	opened, err := b.Open(t.Context(), frontend.OpenRequest{Protocol: req.Protocol, Viewer: req.Viewer, Device: req.Device, PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.StartStream(t.Context(), frontend.SessionAccess{Protocol: req.Protocol, Viewer: req.Viewer, Device: req.Device}, opened.ID, frontend.StreamRequest{Format: frontend.StreamHLS, AdaptiveHLS: true, Continuous: true})
	if err != nil || !tc.last.Decision.VideoCopy || !tc.last.QualityPinned {
		t.Fatalf("copy %+v: %v", tc.last.Decision, err)
	}
}
