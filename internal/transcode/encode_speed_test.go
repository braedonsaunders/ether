package transcode

import (
	"log/slog"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type encodeSpeedWaitSignal struct{ waiting bool }

func (s *encodeSpeedWaitSignal) EncoderInputWaitingForData() bool { return s.waiting }

type encodeSpeedFixture struct {
	s   *Session
	r   *run
	now time.Time
}

// launchFrom starts the same owned HLS producer even for a DASH player.
// Protocol and StableTSOpening are both unset in that request.
func TestLiveProducerCanResize(t *testing.T) {
	for _, container := range []string{ContainerMPEGTS, ContainerFMP4} {
		t.Run(container, func(t *testing.T) {
			m := newTestManager(t, newFakeRunner(), config.Transcode{})
			f := newEncodeSpeedFixture(core.ProtocolHLS)
			d := f.r.spec.Decision
			d.Container = container
			s := startSession(t, m, core.HLSRequest{SessionID: "livetv-test", InputURL: "http://localhost/input", LiveInput: true, OwnedRelay: true, Info: f.r.spec.Info, Decision: d, SegmentDuration: 2 * time.Second, LazyStart: true})
			s.mu.Lock()
			defer s.mu.Unlock()
			if !s.ownedRelay || s.isDASH() || s.contract != nil || s.sourceLimitPicture != nil || s.staticTSQuality || !s.canChangeEncodeQualityLocked(0, 1, 0) {
				t.Fatal("relay producer cannot change at the next unpublished segment")
			}
		})
	}
}

func newEncodeSpeedFixture(proto string) *encodeSpeedFixture {
	r := &run{
		started: time.Unix(1, 0),
		spec: runSpec{
			Protocol: proto,
			Info: core.MediaInfo{Streams: []core.StreamInfo{
				{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, FrameRate: 50},
			}},
			Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", MaxHeight: 2160},
		},
	}
	r.trackEncodeSpeed(Command{Args: []string{"-c:v", "libx264"}})
	f := &encodeSpeedFixture{r: r, s: &Session{proto: proto, sessionEncoding: sessionEncoding{cur: r}}}
	f.s.m = &Manager{opts: options{now: func() time.Time { return f.now }}}
	if proto == core.ProtocolDASH {
		f.s.dash = &dashState{}
	}
	return f
}

func (f *encodeSpeedFixture) report(at, out time.Duration) {
	f.r.progressMu.Lock()
	f.r.progress = Progress{Updated: f.r.started.Add(at), OutTime: out, Frame: int64(out / (20 * time.Millisecond))}
	f.r.progressMu.Unlock()
}

func (f *encodeSpeedFixture) observe(at time.Duration) {
	f.now = f.r.started.Add(at)
	f.s.mu.Lock()
	f.s.observeEncodeSpeedLocked(f.r)
	f.s.mu.Unlock()
}

func (f *encodeSpeedFixture) sample(at, out time.Duration) {
	f.report(at, out)
	f.observe(at)
}

func (f *encodeSpeedFixture) routeSample() encodeSpeedSample {
	m := f.s.m
	if m.encodeSpeeds == nil {
		return encodeSpeedSample{}
	}
	sample, _ := m.encodeSpeeds.Get(m.encodeSpeedKey(f.r.spec, f.r.speedCommand, nil))
	return sample
}

func (f *encodeSpeedFixture) checkSpeeds(t *testing.T, route, ladder float64) {
	t.Helper()
	gotRoute, gotLadder := f.routeSample().speed, f.s.ladderSpeeds[f.r.track]
	if gotRoute != route || gotLadder != (ladderSpeedSample{admission: ladder, estimate: ladder}) {
		t.Fatalf("shared speed = %g, ladder sample = %+v, want %g and %g", gotRoute, gotLadder, route, ladder)
	}
}

func TestEncodeSpeedDropsSourceWaitWindow(t *testing.T) {
	const second = time.Second
	for _, proto := range []string{core.ProtocolHLS, core.ProtocolDASH} {
		t.Run(proto, func(t *testing.T) {
			f := newEncodeSpeedFixture(proto)
			source := &encodeSpeedWaitSignal{}
			f.r.inputWait = source
			f.sample(2*second, 2*second)
			f.sample(4*second, 5*second)
			f.sample(6*second, 6*second)
			f.checkSpeeds(t, 1.5, 1.5)
			previous := f.routeSample()
			if sample := f.r.speedSampler; sample.slow != 1 || sample.ladderSlow != 1 {
				t.Fatalf("expected one slow window before source wait, got %+v", sample)
			}
			if f.s.isDASH() {
				f.s.dash.mpd = []byte("cached")
			}

			// The monitor sees a source wait between FFmpeg reports. The next
			// report spans that gap and arrives before the recovery observation.
			source.waiting = true
			f.observe(7 * second)
			if sample := f.r.speedSampler; sample != (encodeSpeedSampler{}) {
				t.Fatalf("source wait with no fresh progress left sampler state: %+v", sample)
			}
			source.waiting = false
			f.report(8*second, 6500*time.Millisecond)
			f.observe(9 * second)
			f.observe(9500 * time.Millisecond)
			if !f.r.speedSampler.baseline.Updated.IsZero() {
				t.Fatal("progress from before recovery was reused as a baseline")
			}
			f.sample(10*second, 7500*time.Millisecond)
			f.checkSpeeds(t, 1.5, 1.5)
			if got := f.routeSample(); got != previous {
				t.Fatalf("source wait changed the shared route sample: got %+v, want %+v", got, previous)
			}
			if f.s.isDASH() && f.s.dash.mpd == nil {
				t.Fatal("source wait invalidated the DASH manifest")
			}

			f.sample(12*second, 11500*time.Millisecond)
			f.checkSpeeds(t, 2, 2)
		})
	}
}

func TestEncodeSpeedStillMeasuresSlowEncoder(t *testing.T) {
	const second = time.Second
	for _, proto := range []string{core.ProtocolHLS, core.ProtocolDASH} {
		t.Run(proto, func(t *testing.T) {
			f := newEncodeSpeedFixture(proto)
			f.r.inputWait = &encodeSpeedWaitSignal{}
			f.sample(2*second, 2*second)
			f.sample(4*second, 4600*time.Millisecond)
			f.checkSpeeds(t, 1.3, 1.3)
			f.sample(6*second, 6800*time.Millisecond)
			f.checkSpeeds(t, 1.1, 1.1)
			f.sample(8*second, 8700*time.Millisecond)
			f.checkSpeeds(t, 1.1, 1.1)
			if sample := f.r.speedSampler; sample.slow != 0 || sample.ladderSlow != 1 {
				t.Fatalf("0.95x should count only toward ladder withdrawal, got %+v", sample)
			}
			if f.s.isDASH() {
				f.s.dash.mpd = []byte("cached")
			}
			f.sample(10*second, 10300*time.Millisecond)
			f.checkSpeeds(t, 1.1, 0.8)
			if f.s.isDASH() && f.s.dash.mpd != nil {
				t.Fatal("confirmed slow encoder did not invalidate the DASH manifest")
			}
			f.sample(12*second, 11900*time.Millisecond)
			f.checkSpeeds(t, 0.8, 0.8)
		})
	}
}

func TestEncodeSpeedWindowLimits(t *testing.T) {
	const second = time.Second
	t.Run("startup and minimum window", func(t *testing.T) {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		f.sample(second, second)
		if !f.r.speedSampler.baseline.Updated.IsZero() {
			t.Fatal("startup progress was used as a baseline")
		}
		f.sample(2*second, 2*second)
		f.sample(3*second, 4*second)
		f.checkSpeeds(t, 0, 0)
		f.sample(4*second, 5*second)
		f.checkSpeeds(t, 1.5, 1.5)
	})
	t.Run("maximum window", func(t *testing.T) {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		f.sample(2*second, 2*second)
		f.sample(9*second, 16*second)
		f.checkSpeeds(t, 0, 0)
		f.sample(11*second, 19*second)
		f.checkSpeeds(t, 1.5, 1.5)
	})
	t.Run("stale progress", func(t *testing.T) {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		f.sample(2*second, 2*second)
		f.report(4*second, 6*second)
		f.observe(9 * second)
		f.checkSpeeds(t, 0, 0)
		if sample := f.r.speedSampler; sample != (encodeSpeedSampler{}) {
			t.Fatalf("stale progress left sampler state: %+v", sample)
		}
	})
}

func TestLiveSpeedNeedsInputAheadOfPicture(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input, output time.Duration
		lower         bool
	}{
		{"slow encoder", 2 * time.Second, 1600 * time.Millisecond, true},
		{"slow provider", 1600 * time.Millisecond, 1600 * time.Millisecond, false},
		{"fast encoder", 2 * time.Second, 2 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEncodeSpeedFixture(core.ProtocolHLS)
			s, r := f.s, f.r
			s.log = slog.New(slog.DiscardHandler)
			s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
			s.firstSentLogged = true
			s.autoEncodeQuality, s.headerRecovering = true, true // hold actual process replacement
			s.container = ContainerFMP4
			r.speedCommand = Command{}
			r.trackEncodeSpeed(Command{Args: []string{"-c:v", "libx264"}})
			r.produced, r.maxDone = 10, 9
			var given time.Duration
			s.liveInputGiven = func(time.Time) (time.Duration, time.Time) { return given, r.started }
			for i := time.Duration(1); i <= 6; i++ {
				given = i * tc.input
				f.sample(i*2*time.Second, i*tc.output)
			}
			got := s.capacityDecisions[0].MaxHeight
			if (got > 0 && got < 2160) != tc.lower || s.m.encodeSpeeds != nil {
				t.Fatalf("height %d, shared measurement %v", got, s.m.encodeSpeeds != nil)
			}
		})
	}
}

func TestLiveEncodeWindows(t *testing.T) {
	var l LiveEncodeSpeed
	now := time.Unix(1, 0)
	for i, speed := range []float64{.8, .8, 1, .8, .8, .8, .8} {
		got := l.LowerHeight(now.Add(time.Duration(i)*speedSampleWindow), 2160, speed, true)
		if i < 6 && got != 0 || i == 6 && got != 1440 {
			t.Fatalf("window %d chose %d", i, got)
		}
	}
}

func TestLiveReaderPressure(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		piece, cadence, percent int
		speculative, lower      bool
	}{
		{"selected size", 2, 2, 70, false, true},
		{"slightly behind", 2, 2, 96, false, true},
		{"almost", 2, 2, 99, false, true},
		{"six", 6, 6, 70, false, true},
		{"ten", 10, 10, 70, false, true},
		{"six late", 6, 10, 100, false, false},
		{"ten late", 10, 16, 100, false, false},
		{"speculative", 2, 2, 70, true, false},
		{"decoder unchanged", 2, 2, 70, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEncodeSpeedFixture(core.ProtocolHLS)
			s, r := f.s, f.r
			s.log = slog.New(slog.DiscardHandler)
			s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
			s.firstSentLogged = true
			s.qualityPinned, s.speculative, s.headerRecovering = true, tc.speculative, true
			s.container = ContainerMPEGTS
			r.produced, r.maxDone = 10, 9
			var given, out time.Duration
			s.liveInputGiven = func(time.Time) (time.Duration, time.Time) { return given, r.started }
			for sec := 2; sec <= 80; sec += 2 {
				given = time.Duration((1+sec/tc.cadence)*tc.piece) * time.Second
				out = min(given, out+time.Duration(tc.percent)*20*time.Millisecond)
				f.sample(time.Duration(sec)*time.Second, out)
				if d, ok := s.capacityDecisions[0]; ok {
					if tc.name == "decoder unchanged" && r.spec.Decision.MaxHeight == 2160 {
						r.spec.Decision = d
						continue
					}
					if !tc.lower && (tc.name != "decoder unchanged" || d.MaxHeight < 1440) {
						t.Fatalf("unnecessary %dp at %ds", d.MaxHeight, sec)
					}
					if tc.lower {
						t.Logf("first step at %ds", sec)
						return
					}
				}
			}
			if tc.lower || tc.name == "decoder unchanged" && r.spec.Decision.MaxHeight == 2160 {
				t.Fatal("never got smaller")
			}
		})
	}
}

func TestRelayDecodeDeficitDropsFramesOnce(t *testing.T) {
	for _, codec := range []string{"h264", "hevc"} {
		t.Run(codec, func(t *testing.T) {
			f := newEncodeSpeedFixture(core.ProtocolHLS)
			s, r := f.s, f.r
			r.spec.Decision.VideoCodec = codec
			r.spec.Decision.Container = ContainerFMP4
			s.log = slog.New(slog.DiscardHandler)
			s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
			s.firstSentLogged = true
			s.headerRecovering = true
			s.container = ContainerFMP4
			r.produced, r.maxDone = 10, 9
			var given, out time.Duration
			s.liveInputGiven = func(time.Time) (time.Duration, time.Time) { return given, r.started }
			for sec := 2; sec <= 40; sec += 2 {
				given = time.Duration(sec) * time.Second
				out += 1400 * time.Millisecond
				f.sample(given, out)
				if d, ok := s.capacityDecisions[0]; ok {
					r.spec.Decision = d
				}
			}
			if d := r.spec.Decision; d.MaxHeight != 1440 || d.H264FrameRate != 25 {
				t.Fatalf("4K50 after the size step failed to help: %dp at %g", d.MaxHeight, d.H264FrameRate)
			}
			r.spec.Info.Streams = append(r.spec.Info.Streams, core.StreamInfo{Type: "audio", Codec: "aac", Index: 1})
			r.spec.Decision.AudioCodec = "aac"
			r.spec.Decision.AudioStream = 1
			spec := baseSpec(r.spec.Info, r.spec.Decision)
			spec.LiveInput = true
			args := buildArgs(spec)
			full := spec
			full.Decision.H264FrameRate = 0
			old := buildArgs(full)
			for _, key := range []string{"-force_key_frames", "-hls_time", "-af", "-ar", "-c:a"} {
				if argValue(args, key) != argValue(old, key) {
					t.Errorf("clock changed for %s", key)
				}
			}
			if argValue(args, "-c:a") == "" || argValue(args, "-force_key_frames") == "" || hasArg(args, "-g") {
				t.Fatal("expected time-based keyframes")
			}
			if argValue(args, "-skip_frame") != "noref" || argValue(args, "-r") != "25" {
				t.Fatalf("reader did not reduce work: %v", args)
			}
		})
	}
}

// The input keeps only the last 32 segment deliveries. The machine can
// start falling behind later, with a different first delivery each time.
func TestLiveReaderPressureAfterLongTune(t *testing.T) {
	f := newEncodeSpeedFixture(core.ProtocolHLS)
	s, r := f.s, f.r
	s.log = slog.New(slog.DiscardHandler)
	s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
	s.firstSentLogged = true
	s.headerRecovering = true
	s.container = ContainerFMP4
	r.spec.Info.Container = "hls"
	r.produced, r.maxDone = 40, 39
	s.liveInputGiven = func(from time.Time) (time.Duration, time.Time) {
		var first time.Time
		var media time.Duration
		for n := range 32 {
			at := f.now.Add(-time.Duration(31-n) * 2 * time.Second)
			if !at.Before(from) {
				if first.IsZero() {
					first = at
				}
				media += 2 * time.Second
			}
		}
		return media, first
	}
	for sec := 100; sec <= 120; sec += 2 {
		f.sample(time.Duration(sec)*time.Second, time.Duration(sec)*700*time.Millisecond)
	}
	if s.capacityDecisions[0].MaxHeight == 0 {
		t.Fatal("full delivery history hid sustained pressure")
	}
}

func TestLiveStepNearRealtime(t *testing.T) {
	for _, tc := range []struct {
		after float64
		want  bool
	}{{.98, true}, {.955, false}, {1, true}} {
		if LiveStepHelped(.95, tc.after) != tc.want {
			t.Errorf(".95 to %g, want improved %t", tc.after, tc.want)
		}
	}
}

func TestLiveStepAfterReturn(t *testing.T) {
	f := newEncodeSpeedFixture(core.ProtocolHLS)
	s, r := f.s, f.r
	s.log = slog.New(slog.DiscardHandler)
	s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
	s.firstSentLogged = true
	s.headerRecovering = true
	s.container = ContainerMPEGTS
	r.produced, r.maxDone = 10, 9
	s.liveInputGiven = func(time.Time) (time.Duration, time.Time) { return f.now.Sub(r.started), r.started }
	// Nothing has been taken from it yet: it goes on as it is.
	s.firstSentLogged = false
	for n := 1; n <= 6; n++ {
		at := time.Duration(n) * time.Second * 2
		f.sample(at, at*9/10)
	}
	if d, ok := s.capacityDecisions[0]; ok {
		t.Fatalf("an encoder on trial was started anew at %dp", d.MaxHeight)
	}
	s.firstSentLogged = true
	r.speedSampler = encodeSpeedSampler{}
	for stretch := range 2 {
		for n := 1; n <= 6; n++ {
			at := time.Duration((stretch+1)*3600+2*n) * time.Second
			f.sample(at, at*9/10)
		}
		if got := s.capacityDecisions[0].MaxHeight; got != 1440 {
			t.Fatalf("stretch %d got %dp", stretch, got)
		}
		delete(s.capacityDecisions, 0)
		r.speedSampler = encodeSpeedSampler{}
	}
}

func TestLiveRateAtThirtyOrLess(t *testing.T) {
	for _, rate := range []float64{24, 25, 30} {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		spec := f.r.spec
		spec.LiveInput = true
		spec.Info.Video().FrameRate = rate
		spec.Info.Video().Interlaced = rate == 25
		spec.Decision.Reason = lowerQualityForSpeed
		if lighterLiveRate(spec) {
			t.Fatalf("halved %v", rate)
		}
	}
}

func TestLiveStepDeficitShrinks(t *testing.T) {
	for _, tc := range []struct {
		after time.Duration
		want  int
	}{{1960, 1080}, {1910, 1440}} {
		f := newEncodeSpeedFixture(core.ProtocolHLS)
		s, r := f.s, f.r
		s.log = slog.New(slog.DiscardHandler)
		s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
		s.firstSentLogged = true
		s.headerRecovering = true
		s.container = ContainerMPEGTS
		r.produced, r.maxDone = 10, 9
		s.liveInputGiven = func(time.Time) (time.Duration, time.Time) { return f.now.Sub(r.started), r.started }
		var out time.Duration
		for n := 1; n <= 50; n++ {
			gain := time.Duration(1900)
			switch r.spec.Decision.MaxHeight {
			case 1440:
				gain = tc.after
			case 1080:
				gain = 2000
			}
			out += gain * time.Millisecond
			f.sample(time.Duration(n)*2*time.Second, out)
			if d, ok := s.capacityDecisions[0]; ok {
				r.spec.Decision = d
			}
		}
		if got := r.spec.Decision.MaxHeight; got != tc.want {
			t.Errorf("second step at %d ms per 2 s: got %d want %d", tc.after, got, tc.want)
		}
	}
}

func TestLiveRelayClockJitter(t *testing.T) {
	f := newEncodeSpeedFixture(core.ProtocolHLS)
	s, r := f.s, f.r
	s.log = slog.New(slog.DiscardHandler)
	s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
	s.firstSentLogged = true
	s.headerRecovering = true
	s.container = ContainerMPEGTS
	r.produced, r.maxDone = 10, 9
	s.liveInputGiven = func(time.Time) (time.Duration, time.Time) { return f.now.Sub(r.started), r.started }
	rnd := rand.New(rand.NewPCG(1, 2))
	var lag time.Duration
	for at := 2 * time.Second; at <= 24*time.Hour; at += 2 * time.Second {
		lag = max(0, min(1500*time.Millisecond, lag+time.Duration(rnd.IntN(3)-1)*40*time.Millisecond))
		f.sample(at, at-lag)
		if d, ok := s.capacityDecisions[0]; ok {
			t.Fatalf("normal clock variations triggered %dp at %s", d.MaxHeight, at)
		}
	}
}

func TestEncodeBehind(t *testing.T) {
	const second = time.Second
	f := newEncodeSpeedFixture(core.ProtocolHLS)
	behind := func(at time.Duration, want bool) {
		t.Helper()
		f.now = f.r.started.Add(at)
		if f.s.m.roomForPreviewAhead(true) == want || f.s.m.roomForPreviewAhead(false) == want {
			t.Errorf("room for a preview after %s: %v", at, want)
		}
	}
	behind(second, false)
	f.sample(2*second, 4*second)
	f.sample(4*second, 8*second)
	behind(4*second, false)
	f.sample(6*second, 9*second)
	behind(6*second, true) // at the first slow sample
	f.sample(8*second, 13*second)
	behind(35*second, true)
	behind(36*second, false)
}
