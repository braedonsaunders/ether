package transcode

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

// conversion is one that is watched, with an encoder that can be held back.
type conversion struct {
	*encodeSpeedFixture
	proc   *fakeProc
	source *encodeSpeedWaitSignal
}

func newConversion(accel string) *conversion {
	c := &conversion{encodeSpeedFixture: newEncodeSpeedFixture(core.ProtocolHLS), source: &encodeSpeedWaitSignal{}}
	c.s.m.opts = defaultOptions()
	c.s.m.opts.now = func() time.Time { return c.now }
	c.now = c.r.started
	c.s.log, c.s.segDur, c.s.total = slog.New(slog.DiscardHandler), 4*time.Second, 900
	c.s.info, c.s.done = c.r.spec.Info, []map[int]bool{{0: true}}
	c.s.info.Duration, c.s.changed = time.Hour, make(chan struct{})
	life := &encoderLifetime{session: c.s, work: 1, cancel: make(chan struct{})}
	life.encoding.Store(true)
	c.s.encoder, c.s.m.encoders = life, map[*encoderLifetime]struct{}{life: {}}
	c.r.spec.Accel = core.HWAccel{Name: accel, Encoders: []string{"h264_nvenc"}}
	c.begin(c.r)
	return c
}

// begin has r be the run that works.
func (c *conversion) begin(r *run) {
	c.proc = &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
	close(c.proc.done) // so nobody waits for its end
	r.proc, r.produced, r.inputWait = c.proc, 1, c.source
	c.r, c.s.cur, c.s.resumeAt, c.s.endSeg = r, r, -1, -1
	c.s.encoder.runs.Store(1)
}

// measured lets it run at the given speed for two seconds, after two at twice
// the speed of its video.
func (c *conversion) measured(speed float64) {
	const second = time.Second
	c.sample(2*second, 4*second)
	c.sample(4*second, 8*second)
	c.sample(6*second, 8*second+time.Duration(speed*float64(2*second)))
}

// throttle has the encoder so many segments ahead of the player.
func (c *conversion) throttle(ahead int) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	c.r.maxDone = ahead
	c.s.throttleLocked()
	c.reaped()
}

// reaped has the process that was stopped be gone.
func (c *conversion) reaped() {
	if c.s.cur == nil || c.s.cur.finished {
		c.s.encoder.runs.Store(0)
	}
}

func (c *conversion) room() bool { return c.s.m.roomForPreviewAhead() }

// What a running conversion leaves for previews, on the processor and on a
// graphics chip alike.
func TestPreviewsBesideAConversion(t *testing.T) {
	const second = time.Second
	hold := func(c *conversion, at time.Duration) {
		c.observe(at)
		c.throttle(100)
	}
	resume := func(c *conversion, at time.Duration) {
		c.now = c.r.started.Add(at)
		c.throttle(0)
		c.observe(at)
	}
	for _, c := range []struct {
		name string
		run  func(c *conversion)
		room bool
	}{
		{"just started", func(c *conversion) { c.observe(second) }, false},
		{"one report", func(c *conversion) { c.sample(2*second, 4*second) }, false},
		{"4 times", func(c *conversion) { c.measured(4) }, true},
		{"1.3 times", func(c *conversion) { c.measured(1.3) }, true},
		{"1.25 times", func(c *conversion) { c.measured(1.25) }, false},
		{"0.95 times", func(c *conversion) { c.measured(0.95) }, false},
		{"fast again since a moment", func(c *conversion) {
			c.measured(1.25)
			for at := 8 * second; at <= 34*second; at += 2 * second {
				c.sample(at, 2*at)
			}
		}, false},
		{"fast again for half a minute", func(c *conversion) {
			c.measured(1.25)
			for at := 8 * second; at <= 36*second; at += 2 * second {
				c.sample(at, 2*at)
			}
		}, true},
		{"measured 6 s ago", func(c *conversion) { c.measured(4); c.observe(12 * second) }, true},
		{"measured longer ago", func(c *conversion) { c.measured(4); c.observe(12*second + 1) }, false},
		{"held back and never measured", func(c *conversion) { hold(c, second) }, true},
		{"held back for a minute", func(c *conversion) { c.measured(1.25); hold(c, 7*second); c.observe(66 * second) }, true},
		{"held back beside a second run", func(c *conversion) { hold(c, second); c.s.encoder.runs.Store(2) }, false},
		{"fast beside a second run", func(c *conversion) { c.measured(4); c.s.encoder.runs.Store(2) }, false},
		{"resumed and not measured since", func(c *conversion) { c.measured(4); hold(c, 7*second); resume(c, 60*second) }, false},
		{"resumed and measured", func(c *conversion) {
			c.measured(4)
			hold(c, 7*second)
			resume(c, 60*second)
			c.sample(61*second, 17*second)
			c.sample(63*second, 20*second)
		}, true},
		{"resumed and slower", func(c *conversion) {
			c.measured(4)
			hold(c, 7*second)
			resume(c, 60*second)
			c.sample(61*second, 17*second)
			c.sample(63*second, 19*second)
		}, false},
		{"held back again and again", func(c *conversion) {
			// FFmpeg's own figure, since its start, falls below that of the video.
			at, out := 2*second, 4*second
			c.sample(at, out)
			for range 5 {
				at, out = at+2*second, out+4*second
				c.sample(at, out)
				if !c.room() {
					panic("no room while it runs")
				}
				hold(c, at)
				at += 5 * second
				if c.observe(at); !c.room() {
					panic("no room while it is held back")
				}
				resume(c, at)
				at, out = at+second/2, out+second
				c.sample(at, out)
			}
			if own := float64(out) / float64(at); own > 1 {
				panic(own)
			}
		}, true},
		{"its source stops again and again", func(c *conversion) {
			c.measured(4)
			at, out := 6*second, 16*second
			for range 20 {
				c.source.waiting = true
				c.observe(at + second)
				c.source.waiting = false
				c.observe(at + 2*second)
				at, out = at+3*second, out+2*second
				c.sample(at, out)
				if at > 12*second && c.room() {
					panic("room while the film loses time")
				}
			}
		}, false},
	} {
		for _, accel := range []string{AccelNone, AccelNVENC} {
			t.Run(c.name+", "+accel, func(t *testing.T) {
				f := newConversion(accel)
				if _, chip := f.r.spec.videoEncoder(); chip != (accel != AccelNone) {
					t.Fatalf("encodes on a chip: %v", chip)
				}
				c.run(f)
				if got := f.room(); got != c.room {
					t.Errorf("room: %v", got)
				}
				// Beside another film both must have room.
				other := newConversion(accel)
				f.s.m.encoders[other.s.encoder] = struct{}{}
				if f.room() {
					t.Error("room beside a second one that nobody has measured")
				}
				other.throttle(100)
				if got := f.room(); got != c.room {
					t.Errorf("room beside a second one that is held back: %v", got)
				}
			})
		}
	}
}

// waysToStand is every place in the code where a conversion stops or is held
// back, and whether there is room for previews from then on. It may go on by
// itself only where the encoder is far enough ahead or through.
var waysToStand = map[string]struct {
	do   func(c *conversion)
	room bool
}{
	"throttleLocked: pause":             {func(c *conversion) { c.throttle(100) }, true},
	"throttleLocked: pause unsupported": {func(c *conversion) { c.proc.noPause = true; c.throttle(100) }, true},
	"stopForLeadLocked: lead cap":       {func(c *conversion) { c.s.stopForLeadLocked(c.r, 100) }, true},
	"chainOrHoldLocked: segment cap ahead of player": {func(c *conversion) {
		c.r.planEnd, c.r.maxDone = 100, 99
		c.s.chainOrHoldLocked(c.r)
	}, true},
	"finish: goes on later": {func(c *conversion) {
		c.r.finished, c.r.maxDone, c.s.resumeAt = true, 100, 101
	}, true},
	"handleEmptyRestartLocked: goes on later": {func(c *conversion) {
		c.r.finished, c.r.startSeg = true, 100
		c.s.handleEmptyRestartLocked(c.r)
	}, true},

	// Nobody asks for this rendition any more, and its place is given back.
	"retireIdleAdaptiveRunLocked: adaptive rendition idle": {func(c *conversion) {
		c.s.adaptiveHLS = true
		c.s.encoder.encoding.Store(false) // as after each start of a rendition
		c.s.adaptiveLastRequest = c.now.Add(-time.Hour)
		c.s.retireIdleAdaptiveRunLocked(c.now)
	}, true},
	"releasePausedRunLocked": {func(c *conversion) { c.s.releasePausedRunLocked("long player pause") }, true},

	// Something else follows, or nothing more comes.
	"advance: session close":                                    stops("session close"),
	"setBudgetCap: upload budget":                               stops("upload budget"),
	"RequireReplacementRestart: replacement needs a new stream": stops("replacement needs a new stream"),
	"capAdaptiveBitrateLocked: adaptive bitrate cap":            stops("adaptive bitrate cap"),
	"discardSuffixLocked":                                       stops("discard"),
	"SkipDamagedSegment: damaged segment skip":                  stops("damaged segment skip"),
	"SkipDamagedSegment: damaged skip timeout":                  stops("damaged skip timeout"),
	"SkipDamagedSegment: damaged skip canceled":                 stops("damaged skip canceled"),

	// Another run works beside these.
	"watch: pause": {func(c *conversion) {
		c.s.adjacentWarm = &adjacentRungWarm{run: &run{paused: true, proc: c.proc}}
		c.s.encoder.runs.Add(1)
	}, false},
	"advanceHandoffLocked: pause": {func(c *conversion) {
		c.s.handoff = &run{paused: true, proc: c.proc}
		c.s.encoder.runs.Add(1)
	}, false},
}

func stops(reason string) struct {
	do   func(c *conversion)
	room bool
} {
	return struct {
		do   func(c *conversion)
		room bool
	}{func(c *conversion) { c.s.stopRunForLocked(reason) }, false}
}

func TestPreviewsBesideAConversionThatStands(t *testing.T) {
	const second = time.Second
	for way, w := range waysToStand {
		for sample, before := range map[string]func(c *conversion){
			"never measured": func(c *conversion) { c.observe(second) },
			"fast":           func(c *conversion) { c.measured(4) },
			"fast long ago":  func(c *conversion) { c.measured(4); c.observe(20 * second) },
			"slow":           func(c *conversion) { c.measured(1.25) },
		} {
			t.Run(way+", "+sample, func(t *testing.T) {
				c := newConversion(AccelNone)
				before(c)
				c.s.mu.Lock()
				unlocked := strings.HasPrefix(way, "throttleLocked")
				if unlocked {
					c.s.mu.Unlock()
				}
				w.do(c)
				if !unlocked {
					c.reaped()
					c.s.mu.Unlock()
				}
				if got := c.room(); got != w.room {
					t.Errorf("room: %v", got)
				}
				if !c.s.encoder.encoding.Load() {
					return // it is no conversion until the next one begins
				}
				c.s.encoder.runs.Add(1)
				if c.room() {
					t.Error("room while another run works")
				}
				c.s.encoder.runs.Add(-1)
				c.s.pendingStart = true
				if c.room() {
					t.Error("room while a new run is about to start")
				}
			})
		}
	}
	t.Run("the end", func(t *testing.T) {
		c := newConversion(AccelNone)
		c.measured(1.25)
		c.r.finished, c.s.endSeg = true, 899
		if c.room() {
			t.Error("room before the process is gone")
		}
		if c.reaped(); !c.room() {
			t.Error("no room at the end of the film")
		}
		if c.r.finished = false; c.room() {
			t.Error("room before anybody knows how it ended")
		}
		c.r.finished = true
		if c.r.err = errors.New("failed"); c.room() {
			t.Error("room after a failure")
		}
		if c.s.endSeg, c.s.retryRecovering = -1, true; c.room() {
			t.Error("room before it is tried again")
		}
	})
	// Without a way to hold it back, a fast encoder is stopped and started again
	// before anybody can measure it.
	t.Run("stopped and started again and again", func(t *testing.T) {
		c := newConversion(AccelNone)
		for n := range 5 {
			c.sample(second, 20*second)
			c.sample(3*second, 60*second)
			if c.room() {
				t.Fatalf("run %d: room before anybody knows its speed", n)
			}
			c.proc.noPause = true
			if c.throttle(100); c.s.cur != nil || !c.room() {
				t.Fatalf("run %d: no room after it was stopped", n)
			}
			next := &run{started: c.now.Add(second), spec: c.r.spec}
			next.trackEncodeSpeed(Command{Args: []string{"-c:v", "libx264"}})
			c.begin(next)
		}
	})
}

// runReplacements end a run only while another one works or is about to start.
var runReplacements = []string{
	"startRunAttemptLocked", "promoteAdjacentRungLocked", "cancelAdjacentWarmLocked", "stopHandoffLocked",
	"stopRunLocked", "stopRunForLocked", // what the places in the table call
}

// A new place that stops a conversion or holds it back belongs into the table.
func TestWaysToStandAreAllKnown(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "runner.go" { // the process itself
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					called, ok := n.Fun.(*ast.SelectorExpr)
					if !ok {
						break
					}
					way := fn.Name.Name
					switch called.Sel.Name {
					case "stopRunForLocked":
					case "stopRunLocked", "stopCurrentRunLocked":
						if !slices.Contains(runReplacements, way) {
							found[way+": stop"] = true
						}
						return true
					default:
						return true
					}
					if reason, ok := n.Args[0].(*ast.BasicLit); ok {
						text, _ := strconv.Unquote(reason.Value)
						way += ": " + text
					}
					found[way] = true
				case *ast.AssignStmt:
					for i, to := range n.Lhs {
						field, ok := to.(*ast.SelectorExpr)
						if !ok || len(n.Rhs) != len(n.Lhs) {
							continue
						}
						value, _ := n.Rhs[i].(*ast.Ident)
						_, none := n.Rhs[i].(*ast.UnaryExpr)
						switch {
						case field.Sel.Name == "paused" && value != nil && value.Name == "true":
							found[fn.Name.Name+": pause"] = true
						case field.Sel.Name == "resumeAt" && !none && (fn.Name.Name == "finish" || !stopsARun(fn)):
							found[fn.Name.Name+": goes on later"] = true
						}
					}
				}
				return true
			})
		}
	}
	for way := range found {
		if _, ok := waysToStand[way]; !ok {
			t.Errorf("not in the table: %s", way)
		}
	}
	for way := range waysToStand {
		if !found[way] {
			t.Errorf("no longer in the code: %s", way)
		}
	}
}

func stopsARun(fn *ast.FuncDecl) (stops bool) {
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if name, ok := n.(*ast.Ident); ok && name.Name == "stopRunForLocked" {
			stops = true
		}
		return true
	})
	return stops
}

// A run is also held back while it waits to take over from another one.
func TestEncodeSpeedDropsTimeBeforeItTookOver(t *testing.T) {
	const second = time.Second
	c := newConversion(AccelNone)
	c.sample(2*second, 4*second)
	c.r.paused = true
	c.observe(3 * second)
	c.r.paused = false
	c.observe(4 * second)
	c.sample(5*second, 5*second)
	if !c.r.measuredAt.IsZero() {
		t.Error("the time in which it was held back is counted")
	}
	c.sample(7*second, 9*second)
	if !c.room() {
		t.Error("no room beside a fast one")
	}
}

// The end of a real run leaves room at once, however slow it was.
func TestPreviewsAfterTheEnd(t *testing.T) {
	fr := newFakeRunner()
	fr.lastSeg = 3
	m := newTestManager(t, fr, config.Transcode{})
	s := startSession(t, m, transcodeRequest(t, "film"))
	if m.roomForPreviewAhead() {
		t.Error("room beside a run that has just begun")
	}
	get(t, s, 3)
	waitFor(t, "room", m.roomForPreviewAhead)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endSeg < 0 && s.resumeAt < 0 {
		t.Error("room before the run was through")
	}
}

// A video that is converted and sent in one piece is not measured.
func TestNoPreviewsBesideAConversionInOnePiece(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{})
	if _, err := m.StartHLS(t.Context(), core.HLSRequest{SessionID: "http-1", InputURL: "http://127.0.0.1/src", Info: httpInfo(),
		Decision: core.Decision{Kind: core.DecisionTranscode, Container: "mkv"}, Protocol: core.ProtocolHTTP}); err != nil {
		t.Fatal(err)
	}
	if m.roomForPreviewAhead() {
		t.Error("room before it has started")
	}
}

// The time in which an encoder is held back is not its own. Counted, it would
// look slow and lose quality, also when it was held between two looks.
func TestEncodeSpeedDropsHeldTime(t *testing.T) {
	const second = time.Second
	for _, seen := range []bool{false, true} {
		t.Run(fmt.Sprintf("looked at meanwhile %v", seen), func(t *testing.T) {
			f := newConversion(AccelNone)
			throttle := func(ahead int, held bool) {
				t.Helper()
				if f.throttle(ahead); f.proc.isPaused() != held || f.r.paused != held {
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
