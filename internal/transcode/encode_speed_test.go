package transcode

import (
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type encodeSpeedWaitSignal struct{ waiting bool }

func (s *encodeSpeedWaitSignal) EncoderInputWaitingForData() bool { return s.waiting }

type encodeSpeedFixture struct {
	s   *Session
	r   *run
	now time.Time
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

// What a conversion leaves for previews, on the processor and on a graphics
// chip alike.
func TestPreviewsBesideAConversion(t *testing.T) {
	const second = time.Second
	// measured lets a conversion run at the given speed for two seconds, after
	// two at twice the speed of its video.
	measured := func(f *encodeSpeedFixture, speed float64) {
		f.sample(2*second, 4*second)
		f.sample(4*second, 8*second)
		f.sample(6*second, 8*second+time.Duration(speed*float64(2*second)))
	}
	hold := func(f *encodeSpeedFixture, at time.Duration) {
		f.r.paused = true
		f.observe(at)
	}
	resume := func(f *encodeSpeedFixture, at time.Duration) {
		f.r.paused = false
		f.observe(at)
	}
	for _, c := range []struct {
		name string
		run  func(f *encodeSpeedFixture)
		room bool
	}{
		{"just started", func(f *encodeSpeedFixture) { f.observe(second) }, false},
		{"one report", func(f *encodeSpeedFixture) { f.sample(2*second, 4*second) }, false},
		{"4 times", func(f *encodeSpeedFixture) { measured(f, 4) }, true},
		{"1.3 times", func(f *encodeSpeedFixture) { measured(f, 1.3) }, true},
		{"1.25 times", func(f *encodeSpeedFixture) { measured(f, 1.25) }, false},
		{"0.95 times", func(f *encodeSpeedFixture) { measured(f, 0.95) }, false},
		{"fast again since a moment", func(f *encodeSpeedFixture) {
			measured(f, 1.25)
			f.sample(8*second, 20*second)
			f.sample(34*second, 90*second)
			f.sample(35500*time.Millisecond, 93*second)
		}, false},
		{"fast again for half a minute", func(f *encodeSpeedFixture) {
			measured(f, 1.25)
			for at := 8 * second; at <= 36*second; at += 2 * second {
				f.sample(at, 2*at)
			}
		}, true},
		{"no progress for 4 s", func(f *encodeSpeedFixture) { measured(f, 4); f.observe(10 * second) }, true},
		{"no progress for longer", func(f *encodeSpeedFixture) { measured(f, 4); f.observe(10*second + 1) }, false},
		{"reports too far apart", func(f *encodeSpeedFixture) { measured(f, 4); f.sample(12500*time.Millisecond, 40*second) }, false},
		{"held back and never measured", func(f *encodeSpeedFixture) { f.sample(second, 40*second); hold(f, second) }, true},
		{"held back for a minute", func(f *encodeSpeedFixture) { measured(f, 1.25); hold(f, 66*second) }, true},
		{"held back beside a second run of its own", func(f *encodeSpeedFixture) {
			hold(f, second)
			f.s.encoder.runs.Store(2)
		}, false},
		{"just resumed and never measured", func(f *encodeSpeedFixture) { hold(f, second); resume(f, 60*second) }, false},
		{"just resumed", func(f *encodeSpeedFixture) { measured(f, 1.3); hold(f, 7*second); resume(f, 60*second) }, true},
		{"resumed, but without progress", func(f *encodeSpeedFixture) {
			measured(f, 1.3)
			hold(f, 7*second)
			resume(f, 60*second)
			f.observe(64*second + 1)
		}, false},
		{"resumed and slower", func(f *encodeSpeedFixture) {
			measured(f, 1.3)
			hold(f, 7*second)
			resume(f, 60*second)
			f.sample(61*second, 13*second)
			f.sample(63*second, 15*second)
		}, false},
		{"held back again and again", func(f *encodeSpeedFixture) {
			// FFmpeg's own figure, since its start, falls below that of the video.
			at, out := 2*second, 4*second
			f.sample(at, out)
			for range 5 {
				at, out = at+2*second, out+4*second
				f.sample(at, out)
				hold(f, at)
				at += 5 * second
				resume(f, at)
				at, out = at+second/2, out+second
				f.sample(at, out)
			}
			if own := float64(out) / float64(at); own > 1 {
				panic(own)
			}
		}, true},
	} {
		for _, accel := range []string{AccelNone, AccelNVENC} {
			t.Run(c.name+", "+accel, func(t *testing.T) {
				f := newEncodeSpeedFixture(core.ProtocolHLS)
				f.r.spec.Accel = core.HWAccel{Name: accel, Encoders: []string{"h264_nvenc"}}
				if _, chip := f.r.spec.videoEncoder(); chip != (accel != AccelNone) {
					t.Fatalf("encodes on a chip: %v", chip)
				}
				f.s.encoder = &encoderLifetime{}
				f.s.encoder.encoding.Store(true)
				f.s.m.encoders = map[*encoderLifetime]struct{}{f.s.encoder: {}}
				c.run(f)
				if got := f.s.m.roomForPreviewAhead(); got != c.room {
					t.Errorf("room: %v", got)
				}
				// Beside another one both must have room.
				other := &encoderLifetime{}
				other.encoding.Store(true)
				f.s.m.encoders[other] = struct{}{}
				if f.s.m.roomForPreviewAhead() {
					t.Error("room beside a second one that nobody has measured")
				}
				other.pace.held.Store(true)
				if got := f.s.m.roomForPreviewAhead(); got != c.room {
					t.Errorf("room beside a second one that is held back: %v", got)
				}
			})
		}
	}
}

// The time in which an encoder is held back is not its own. Counted, it would
// look slow and lose quality, also when it was held between two looks.
func TestEncodeSpeedDropsHeldTime(t *testing.T) {
	const second = time.Second
	for _, seen := range []bool{false, true} {
		t.Run(fmt.Sprintf("looked at meanwhile %v", seen), func(t *testing.T) {
			f := newEncodeSpeedFixture(core.ProtocolHLS)
			proc := &fakeProc{done: make(chan struct{})}
			f.r.proc, f.r.produced = proc, 1
			f.s.log, f.s.segDur, f.s.info = slog.New(slog.DiscardHandler), 4*second, f.r.spec.Info
			f.s.m.opts = defaultOptions()
			f.s.m.opts.now = func() time.Time { return f.now }
			f.s.info.Duration, f.s.done = time.Hour, []map[int]bool{{0: true}}
			throttle := func(maxDone int, held bool) {
				t.Helper()
				f.s.mu.Lock()
				defer f.s.mu.Unlock()
				f.r.maxDone = maxDone
				f.s.throttleLocked()
				if proc.isPaused() != held || f.r.paused != held {
					t.Fatalf("held back: %v", !held)
				}
			}
			for at := 2 * second; at <= 20*second; at += 2 * second {
				f.sample(at, 2*at)
			}
			slow := f.r.speedSampler
			f.now = f.r.started.Add(20100 * time.Millisecond)
			throttle(1000, true)
			if seen {
				f.observe(21 * second)
			}
			f.now = f.r.started.Add(21500 * time.Millisecond)
			throttle(0, false)
			f.observe(21600 * time.Millisecond)
			f.sample(22100*time.Millisecond, 41200*time.Millisecond)
			f.sample(23600*time.Millisecond, 44200*time.Millisecond)
			if got := f.r.speedSampler; got.slow != slow.slow || got.ladderSlow != slow.ladderSlow {
				t.Errorf("it looks slow: %+v", got)
			}
			f.checkSpeeds(t, 2, 2)
			f.sample(24100*time.Millisecond, 45200*time.Millisecond)
			f.checkSpeeds(t, 2, 2)
		})
	}
}
