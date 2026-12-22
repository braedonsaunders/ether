package livetv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func uhdMeasured(speed float64) *transcode.ChannelCapability {
	c := measuredAt(12, 9)
	c.Tiers = append(c.Tiers, transcode.ChannelTier{Codec: "hevc", Height: 2160, Backend: transcode.AccelNVENC, Speed: speed, Cores: .4})
	for i := range c.Tiers {
		c.Tiers[i].Backend = transcode.AccelNVENC
	}
	return c
}

var uhdHardware = core.HWAccel{Name: transcode.AccelNVENC, Encoders: []string{"h264_nvenc", "hevc_nvenc"}}

func TestUHDChannelNeedsTheServerAndTheViewer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		measured *transcode.ChannelCapability
		viewer   bool
		failed   bool
		height   int
		limit    core.ChannelPictureLimit
	}{
		{"passes", uhdMeasured(2.4), true, false, 2160, core.ChannelPictureUnlimited},
		{"too slow", uhdMeasured(1.3), true, false, 1080, core.ChannelPictureGraphics},
		{"4K did not run in the check", measuredAt(12, 9), true, false, 1080, core.ChannelPictureGraphics},
		{"app cannot play it", uhdMeasured(2.4), false, false, 1080, core.ChannelPictureNextStart},
		{"failed here before", uhdMeasured(2.4), true, true, 1080, core.ChannelPictureNextStart},
		{"not checked", nil, true, false, 1080, core.ChannelPictureUntested},
	} {
		if tc.measured != nil {
			for i := range tc.measured.Tiers {
				tc.measured.Tiers[i].Backend = transcode.AccelNVENC
			}
		}
		s := testService(t, Options{Transcoder: &pictureTranscoder{hw: uhdHardware, cores: 8, measured: tc.measured}})
		s.uhdFailed.Store(tc.failed)
		if p := s.newLibraryPicture(true, tc.viewer); p.height != tc.height || p.limit != tc.limit || p.reason == "" {
			t.Errorf("%s: %dp limit %q reason %q, want %dp %q", tc.name, p.height, p.limit, p.reason, tc.height, tc.limit)
		}
	}
}

type uhdTranscoder struct {
	pictureTranscoder
	plays bool
}

func (u *uhdTranscoder) Decide(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions) core.Decision {
	if v := info.Video(); v != nil && v.Codec == "hevc" {
		if u.plays {
			return core.Decision{Kind: core.DecisionDirectPlay}
		}
		return core.Decision{Kind: core.DecisionTranscode}
	}
	return u.fakeContinuousTranscoder.Decide(info, caps, opts)
}

// Whatever fails in the 4K path, the same tune ends in a 1080p picture.
func TestUHDChannelThatCannotStartPlaysAt1080p(t *testing.T) {
	for _, broken := range []bool{false, true} {
		runner := &brokenUHDRunner{mvSeqRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}, broken: broken}
		tc := &uhdTranscoder{plays: true}
		tc.hw, tc.cores, tc.measured, tc.runner = uhdHardware, 8, uhdMeasured(2.4), runner
		s := testService(t, Options{Transcoder: tc})
		c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "93", Kind: "virtual", OffAir: true, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		viewer := &session{info: SessionInfo{ID: "v", Channel: c}, user: core.User{ID: 1, IsOwner: true}}
		if err := s.startBroadcast(t.Context(), viewer); err != nil {
			t.Fatalf("broken=%v: the tune failed: %v", broken, err)
		}
		want := 2160
		if broken {
			want = 1080
		}
		if got := viewer.broadcast.broadcast.format.Height; got != want {
			t.Errorf("broken=%v: working picture %dp, want %dp", broken, got, want)
		}
		last := runner.requests[len(runner.requests)-1].Decision
		if last.MaxHeight != want || last.VideoCodec != pictureCodec(want) {
			t.Errorf("broken=%v: sends %s %dp", broken, last.VideoCodec, last.MaxHeight)
		}
		viewer.broadcast.close()
		if s.uhdFailed.Load() != broken {
			t.Errorf("broken=%v: 4K remembered as failed: %v", broken, s.uhdFailed.Load())
		}
	}
}

type brokenUHDRunner struct {
	*mvSeqRunner
	broken bool
}

func (r *brokenUHDRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	if r.broken && req.Decision.MaxHeight > 1080 {
		return nil, errors.New("hevc_nvenc: no capable devices found")
	}
	return r.mvSeqRunner.StartEncoder(ctx, req)
}

// The first NVIDIA run failed on its first picture; the programme must still air.
func TestUHDSourceFallsBackToTheProcessor(t *testing.T) {
	f := transcode.RawFormat{Width: 3840, Height: 2160, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
	for _, tc := range []struct {
		name     string
		transfer string
		works    func(transcode.DecoderRequest) bool
		tries    int
		ok       bool
	}{
		{"card works", "smpte2084", func(r transcode.DecoderRequest) bool { return true }, 1, true},
		{"card fails", "smpte2084", func(r transcode.DecoderRequest) bool { return r.SoftwareDecode }, 2, true},
		{"only the ordinary decoder works", "bt709", func(r transcode.DecoderRequest) bool { return !r.Convert }, 3, true},
		{"HDR that nothing can convert", "smpte2084", func(r transcode.DecoderRequest) bool { return !r.Convert }, 2, false},
	} {
		tries := 0
		runner := &broadcastFakeRunner{decoder: func(_ context.Context, r transcode.DecoderRequest) (transcode.Decoder, error) {
			tries++
			if !tc.works(r) {
				return nil, errors.New("hwdownload: Input frame is not the in the configured hwframe context")
			}
			return &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, nil
		}}
		p := &scheduleBroadcastPlanner{s: testService(t, Options{}), channel: testChannel(), format: f, runner: runner}
		d, _, err := p.startProgrammeDecoder(t.Context(), t.Context(), transcode.DecoderRequest{Format: f, InputVideo: &core.StreamInfo{Type: "video", Codec: "hevc", ColorTransfer: tc.transfer}})
		if (err == nil) != tc.ok || tries != tc.tries {
			t.Errorf("%s: err %v after %d tries, want ok=%v after %d", tc.name, err, tries, tc.ok, tc.tries)
		}
		if d != nil {
			d.Close()
		}
	}
}
