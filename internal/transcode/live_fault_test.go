package transcode

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// talkingRunner lets each run on the card say something.
type talkingRunner struct {
	*fakeRunner
	says string
}

func (r talkingRunner) Start(cmd Command) (Process, error) {
	p, err := r.fakeRunner.Start(cmd)
	if err == nil && slices.Contains(cmd.Args, "-hwaccel") {
		_, _ = io.WriteString(cmd.Stderr, r.says+"\n")
	}
	return p, err
}

// A channel that the card can't process goes on on the processor. The log and the
// owner's problem have what ffmpeg said, without the address and the channel's name. Only
// a fault of the card itself takes it away from everybody else.
func TestLiveHardwareFaultTellsWhatFFmpegSaid(t *testing.T) {
	for name, tc := range map[string]struct {
		stderr, said string
		failed       bool // the card, for everybody
	}{
		"this picture": {"    service_name    : Channel Five\n[in#0] Opening 'http://tv.example/live/user/secret/5.ts' failed once\nImpossible to convert between the formats supported by the filter 'Parsed_scale_cuda_0' and the filter 'auto_scale_0'\n[vf#0:0] Error reinitializing filters!", "Parsed_scale_cuda_0", false},
		"the card":     {"[h264] Device setup failed for decoder on input stream #0:0: Cannot allocate memory", "Cannot allocate memory", true},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			bus, rec := events.NewTestBus(t)
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithEvents(bus))
			var log lockedBuffer
			m.log = slog.New(slog.NewTextHandler(&log, nil))
			st := *m.hardware()
			st.hw = core.HWAccel{Name: AccelNVENC, Encoders: []string{"h264_nvenc"}}
			st.feat.hwaccels = map[string]bool{"cuda": true}
			st.feat.filters = map[string]bool{"hwdownload": true, "scale_cuda": true}
			st.feat.decode = nil
			m.state.Store(&st)
			hw := st.hw
			m.runner = talkingRunner{fr, tc.stderr}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			state := &LiveDecodeState{}
			dec, err := m.StartDecoder(ctx, DecoderRequest{
				SessionID: "channel", InputURL: "http://127.0.0.1:1/grant/secret", InputFormat: "mpegts", Live: true, LiveDecode: state,
				Format:     RawFormat{Width: 1280, Height: 720, FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"},
				InputVideo: &core.StreamInfo{Type: "video", Codec: "h264", PixelFormat: "yuv420p", Width: 1920, Height: 1080, FrameRate: 25},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer dec.Close()
			go func() { _, _ = dec.Next(ctx) }()
			fallback, err := events.DecodePayload[events.PlaybackTranscodeFallbackPayload](rec.WaitFor(t, events.EventPlaybackTranscodeFallback, time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			for where, text := range map[string]string{"log": log.String(), "problem": fallback.FFmpegError} {
				if !strings.Contains(text, tc.said) || strings.Contains(text, "secret") || strings.Contains(text, "tv.example") || strings.Contains(text, "Channel Five") {
					t.Errorf("%s: %s", where, text)
				}
			}
			if !strings.Contains(fallback.SourceVideo, "1920x1080") || !strings.Contains(fallback.FFmpegArgs, "-hwaccel") || strings.Contains(fallback.FFmpegArgs, "secret") || !strings.Contains(log.String(), "hardware="+hw.Name) {
				t.Errorf("told %+v, log %s", fallback, log.String())
			}
			if _, failed := m.hardwareFailedUntil(hw); failed != tc.failed {
				t.Errorf("the card counts as failed: %t", failed)
			}
		})
	}
}

func (m *Manager) hardwareFailedUntil(hw core.HWAccel) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	until, failed := m.hwFailed[routeFor(hw)]
	return until, failed
}
