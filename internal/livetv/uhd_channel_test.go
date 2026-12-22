package livetv

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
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
			return core.Decision{Kind: core.DecisionRemux, VideoCopy: opts.DirectStream}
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
		viewer := &session{info: SessionInfo{ID: "v", Channel: c}, user: core.User{ID: 1, IsOwner: true},
			caps: core.ClientCaps{Protocol: "vela", VideoCodecs: []string{"hevc", "h264"}, MaxHeight: 2160, MaxBitrateKbps: 80000}}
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

// Only an encoder that does not run may cost other viewers their 4K channels.
func TestCancelledOrBusyUHDStartDoesNotTurnUHDOff(t *testing.T) {
	for name, failure := range map[string]error{"cancelled": context.Canceled, "no free encoder": transcode.ErrTooManyTranscodes} {
		runner := &refusingUHDRunner{mvSeqRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}, failure: failure}
		tc := &uhdTranscoder{plays: true}
		tc.hw, tc.cores, tc.measured, tc.runner = uhdHardware, 8, uhdMeasured(2.4), runner
		s := testService(t, Options{Transcoder: tc})
		c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "94", Kind: "virtual", OffAir: true, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		if errors.Is(failure, context.Canceled) {
			runner.cancel = cancel
		}
		first := &session{info: SessionInfo{ID: "a", Channel: c}, user: core.User{ID: 1, IsOwner: true}}
		if err := s.startBroadcast(ctx, first); err == nil {
			first.broadcast.close()
			s.broadcasts.invalidate(c.ID, false)
		}
		cancel()
		if s.uhdFailed.Load() {
			t.Fatalf("%s: turned 4K off for everyone", name)
		}
		runner.failure = nil
		second := &session{info: SessionInfo{ID: "b", Channel: c}, user: core.User{ID: 2, IsOwner: true}}
		if err := s.startBroadcast(t.Context(), second); err != nil {
			t.Fatalf("%s: the next tune failed: %v", name, err)
		}
		if got := second.broadcast.broadcast.format.Height; got != 2160 {
			t.Errorf("%s: the next tune got %dp, want 4K", name, got)
		}
		second.broadcast.close()
	}
}

type refusingUHDRunner struct {
	*mvSeqRunner
	failure error
	cancel  context.CancelFunc
}

func (r *refusingUHDRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	if r.failure != nil && req.Decision.MaxHeight > 1080 {
		if r.cancel != nil {
			r.cancel()
		}
		return nil, r.failure
	}
	return r.mvSeqRunner.StartEncoder(ctx, req)
}

type smallMemoryTranscoder struct{ pictureTranscoder }

func (*smallMemoryTranscoder) UHDChannelMemory() bool { return false }

func TestUHDChannelNeedsMemoryNow(t *testing.T) {
	tc := &smallMemoryTranscoder{pictureTranscoder{hw: uhdHardware, cores: 8, measured: uhdMeasured(2.4)}}
	if p := testService(t, Options{Transcoder: tc}).newLibraryPicture(true, true); p.height != 1080 || p.limit != core.ChannelPictureMemory || p.grant == nil {
		t.Fatalf("picture with too little memory = %dp limit %q", p.height, p.limit)
	}
}

// Every route's real decision, as it reaches a channel: apps stream channels, so
// one that takes HEVC only as a file does not get 4K.
func TestUHDChannelAsksWhatAnAppStreams(t *testing.T) {
	m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none"}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s := testService(t, Options{Transcoder: m})
	both := []string{"hevc", "h264"}
	for name, tc := range map[string]struct {
		caps core.ClientCaps
		want bool
	}{
		"Vela on Android, TS": {core.ClientCaps{Protocol: "vela", Product: "Vela", Platform: "Android", VideoCodecs: both, AudioCodecs: []string{"aac"}, Containers: []string{"mp4", "mpegts", "ts", "mkv"},
			HLSContainers: []string{"ts", "fmp4"}, HDR10: true, MaxHeight: 2160, MaxBitrateKbps: 80000}, true},
		"Vela in a browser, fMP4":   {core.ClientCaps{Protocol: "vela", Product: "Vela", Platform: "Web", VideoCodecs: both, AudioCodecs: []string{"aac"}, Containers: []string{"mp4"}, HLSContainers: []string{"fmp4"}, MaxHeight: 2160}, true},
		"1080p screen":              {core.ClientCaps{VideoCodecs: both, AudioCodecs: []string{"aac"}, MaxHeight: 1080}, false},
		"slow connection":           {core.ClientCaps{VideoCodecs: both, AudioCodecs: []string{"aac"}, MaxHeight: 2160, MaxBitrateKbps: 12000}, false},
		"no HEVC":                   {core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, MaxHeight: 2160}, false},
		"HEVC files, H.264 streams": {core.ClientCaps{VideoCodecs: both, TranscodeVideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mkv", "mpegts"}, MaxHeight: 2160}, false},
		"guide preview":             {core.ClientCaps{VideoCodecs: both, AudioCodecs: []string{"aac"}, MaxHeight: 2160, GuidePreview: true}, false},
	} {
		if got := s.playsUHDChannel(tc.caps); got != tc.want {
			t.Errorf("%s: 4K %v, want %v", name, got, tc.want)
		}
	}
}

type openingPlayback struct {
	fakePlayback
	known              bool
	ordinary, uhd      time.Duration
	noOrdinary, badUHD bool
	mu                 sync.Mutex
	stopped            []string
}

func (p *openingPlayback) ChannelReadyRelease(_ context.Context, _ *core.User, _ core.RatingKey, c core.ClientCaps) (string, bool) {
	return "uhd", p.known && c.ChannelPreloadMaxHeight() == 2160
}

func (p *openingPlayback) PrepareChannel(ctx context.Context, _ *core.User, key core.RatingKey, c core.ClientCaps, _ string) (*core.PlaySession, error) {
	id, wait, refuse := "ordinary", p.ordinary, p.noOrdinary
	if c.OpensReadyUHDChannelSource() {
		id, wait, refuse = "uhd", p.uhd, p.badUHD
	}
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if refuse {
		return nil, core.ErrNotAvailable
	}
	return &core.PlaySession{ID: id, Key: key, Info: core.MediaInfo{Duration: 2 * time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}},
		Resolution: &core.Resolution{Release: core.Release{ID: id}}}, nil
}
func (p *openingPlayback) InputURL(id string) string { return "http://source/" + id }
func (p *openingPlayback) Stop(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = append(p.stopped, id)
}

// A tune starts with a 4K copy only if one is known to be ready and has opened by
// the time the ordinary copy would air. It never waits for one.
func TestUHDChannelOpensAReadyUHDCopyFirst(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name   string
		pb     *openingPlayback
		height int
		want   string
		took   time.Duration
	}{
		{"ready", &openingPlayback{known: true, ordinary: s, uhd: s / 2}, 2160, "uhd", s / 2},
		{"ready just after the ordinary copy", &openingPlayback{known: true, ordinary: s, uhd: s + time.Millisecond}, 2160, "ordinary", s},
		{"slow", &openingPlayback{known: true, ordinary: s, uhd: 5 * s}, 2160, "ordinary", s},
		{"does not open", &openingPlayback{known: true, ordinary: s, uhd: s / 2, badUHD: true}, 2160, "ordinary", s},
		{"the only copy", &openingPlayback{known: true, ordinary: s, uhd: 3 * s, noOrdinary: true}, 2160, "uhd", 3 * s},
		{"none known", &openingPlayback{ordinary: s, uhd: 0}, 2160, "ordinary", s},
		{"1080p channel", &openingPlayback{known: true, ordinary: s, uhd: 0}, 1080, "ordinary", s},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := transcode.RawFormat{Width: tc.height * 16 / 9, Height: tc.height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
				runner := &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
					return &broadcastFakeDecoder{format: f, closed: make(chan struct{}), value: 90}, nil
				}}
				now := time.Now()
				c := testChannel()
				p := &scheduleBroadcastPlanner{s: testService(t, Options{Playback: tc.pb, Now: time.Now}), channel: c, user: core.User{ID: 1, IsOwner: true}, format: f, runner: runner, sourceKbps: 3000}
				if _, err := p.s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				now = time.Now()
				plan := p.programme(Programme{ID: "opening", ChannelID: c.ID, Start: now.Add(-time.Minute), End: now.Add(time.Hour), Item: c.Items[0]})
				d, release, err := plan.open(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if took := time.Since(now); took != tc.took {
					t.Errorf("opened after %s, want %s", took, tc.took)
				}
				if got := p.sourceStateLocked(plan.id).release; got != tc.want {
					t.Errorf("opened %q, want %q", got, tc.want)
				}
				synctest.Wait()
				if slices.Contains(tc.pb.stopped, tc.want) {
					t.Error("the copy on air was stopped")
				}
				d.Close()
				release()
			})
		})
	}
}

type dyingUHDRunner struct {
	*mvSeqRunner
	dead atomic.Bool
}

func (r *dyingUHDRunner) StartEncoder(ctx context.Context, req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
	enc, err := r.mvSeqRunner.StartEncoder(ctx, req)
	if err == nil && req.Decision.MaxHeight > 1080 {
		enc = &dyingEncoder{enc, &r.dead}
	}
	return enc, err
}

type dyingEncoder struct {
	transcode.ContinuousEncoder
	dead *atomic.Bool
}

func (e *dyingEncoder) Write(ctx context.Context, f transcode.RawFrame) error {
	if e.dead.Load() {
		return errors.New("hevc_nvenc: device lost")
	}
	return e.ContinuousEncoder.Write(ctx, f)
}

// A picture keeps its size, so a 4K channel whose encoder stops ends, and its
// viewers join again at 1080p.
func TestUHDEncoderThatStopsOnAirGoesTo1080p(t *testing.T) {
	runner := &dyingUHDRunner{mvSeqRunner: &mvSeqRunner{segment: 2 * time.Second, readyIndex: true}}
	tc := &uhdTranscoder{plays: true}
	tc.hw, tc.cores, tc.measured, tc.runner = uhdHardware, 8, uhdMeasured(2.4), runner
	s := testService(t, Options{Transcoder: tc})
	c, err := s.SaveChannel(t.Context(), Channel{Name: "UHD", Number: "93", Kind: "virtual", OffAir: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	viewer := &session{info: SessionInfo{ID: "v", Channel: c}, user: core.User{ID: 1, IsOwner: true}, caps: core.ClientCaps{VideoCodecs: []string{"hevc", "h264"}}}
	if err := s.startBroadcast(t.Context(), viewer); err != nil {
		t.Fatal(err)
	}
	old := viewer.broadcast
	if old.broadcast.format.Height != 2160 {
		t.Fatalf("started at %dp", old.broadcast.format.Height)
	}
	runner.dead.Store(true)
	select {
	case <-old.broadcast.ctx.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("the 4K output went on without its encoder")
	}
	if err := s.startBroadcast(t.Context(), viewer); err != nil {
		t.Fatalf("joining again: %v", err)
	}
	defer viewer.broadcast.close()
	if got := viewer.broadcast.broadcast.format.Height; got != 1080 {
		t.Errorf("joined again at %dp", got)
	}
}

func TestUHDChannelNeedsRoomForOtherEncoders(t *testing.T) {
	for limit, height := range map[int]int{0: 2160, 1: 1080, 2: 1080, 3: 1080, 4: 2160} {
		s := testService(t, Options{Transcoder: limitedTranscoder{&pictureTranscoder{hw: uhdHardware, cores: 8, measured: uhdMeasured(2.4)}, limit}})
		if p := s.newLibraryPicture(true, true); p.height != height || !p.upgraded {
			t.Errorf("limit %d: %+v, want %dp", limit, p, height)
		}
	}
}
