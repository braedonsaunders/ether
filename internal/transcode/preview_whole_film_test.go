package transcode

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// wholeRig is a store that may ask the service of what plays.
type wholeRig struct {
	*aheadRig
	busy   map[string]bool // plays that need their source
	never  bool            // the source has no spare reads
	answer func(ctx context.Context, at time.Duration) (asked bool, err error)
	from   []string // whose link each frame came through
	leaves int      // questions whether the service may be asked
}

func inWholeBubble(t *testing.T, nearby time.Duration, test func(*testing.T, *wholeRig)) {
	t.Helper()
	w := &wholeRig{busy: map[string]bool{}}
	inAheadBubble(t, func(o *ThumbOptions) {
		o.Ahead.Spacing, o.Ahead.WholeFilm = nearby, time.Minute
		o.Ahead.SpareReady = func(input string) (now, ever bool) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.leaves++
			return !w.never && !w.busy[strings.TrimPrefix(input, "http://127.0.0.1/")], !w.never
		}
		o.Ahead.SpareInput = func(ctx context.Context, input string, at time.Duration) (string, func(), bool, error) {
			w.mu.Lock()
			w.opened, w.began = append(w.opened, at), append(w.began, time.Now())
			w.from = append(w.from, strings.TrimPrefix(input, "http://127.0.0.1/"))
			answer := w.answer
			w.mu.Unlock()
			if answer != nil {
				if asked, err := answer(ctx, at); err != nil {
					return "", nil, asked, err
				}
			}
			return "http://127.0.0.1/clip", func() {}, true, nil
		}
	}, func(t *testing.T, r *aheadRig) {
		w.aheadRig = r
		test(t, w)
	})
}

func minutes(at ...int) (out []int) {
	for _, m := range at {
		out = append(out, m*60)
	}
	return out
}

func TestWholeFilm(t *testing.T) {
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		if !r.thumbs.TrickplayAhead() {
			t.Error("wants no reports")
		}
		r.arrive(0, 10, 60) // without the other setting that says nothing
		src := r.source("film", 16*time.Minute)
		r.report(src, 7*time.Minute)
		r.through()
		r.made("the whole film", minutes(10, 0, 5, 15, 7, 8, 6, 9, 4, 11, 3, 12, 2, 13, 1, 14)...)
		if bif, ok := r.thumbs.TrickplayBIF("film"); !ok || len(bif) == 0 {
			t.Error("no index although each minute has a frame")
		}
		if state, _ := r.thumbs.TrickplayState("film", src.Info.Duration); state.Generating {
			t.Error("apps must not wait for these")
		}
		if n := r.now().looks; n != 0 {
			t.Errorf("%d looks at what is here", n)
		}
	})
}

// An app may show a frame for the places after it until those have their own.
// The places of which it is told are still only those that have one.
func TestWholeFilmReach(t *testing.T) {
	inWholeBubble(t, 10*time.Second, func(t *testing.T, r *wholeRig) {
		r.arrive(0)
		src := r.source("film", 6*time.Minute)
		r.thumbs.SetPreviewAhead(10*time.Second, 5*time.Minute)
		r.report(src, 0)
		r.through()
		r.made("both", 0, 300)
		time.Sleep(2 * aheadAnnounce) // all are told of
		synctest.Wait()
		for _, c := range []struct{ whole, reach time.Duration }{{5 * time.Minute, 10 * time.Minute}, {0, 0}, {time.Minute, 10 * time.Minute}} {
			r.thumbs.SetPreviewAhead(10*time.Second, c.whole)
			state, _ := r.thumbs.TrickplayState("film", src.Info.Duration)
			if state.Reach != c.reach || !bytes.Equal(state.Slots, []byte{1, 0, 0, 0x40}) {
				t.Errorf("every %v: reach %v, places %x", c.whole, state.Reach, state.Slots)
			}
		}
	})
}

// What is here costs nothing, so it goes first.
func TestWholeFilmAfterWhatIsHere(t *testing.T) {
	inWholeBubble(t, 10*time.Second, func(t *testing.T, r *wholeRig) {
		r.arrive(0, 10, 20)
		src := r.source("film", 4*time.Minute)
		r.report(src, 0)
		r.through()
		r.made("both", 0, 10, 20, 60, 120, 180)
		r.set(func() {
			if n := len(r.from); n != 3 {
				t.Errorf("the service was asked for %d frames, want 3", n)
			}
		})
		r.arrive(30, 60)
		r.through()
		r.made("more is here", 30)
	})
}

func TestWholeFilmWaitsForLeave(t *testing.T) {
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		src := r.source("film", 2*time.Minute)
		r.set(func() { r.refused = true })
		r.report(src, 0)
		r.through()
		r.made("no room")
		r.set(func() { r.refused, r.busy["film"] = false, true })
		r.through()
		r.made("a play that needs its source")
		r.set(func() { r.busy["film"] = false })
		r.through()
		r.made("both free", 0, 60)
	})
	for name, change := range map[string]func(*wholeRig){
		"switched off":      func(r *wholeRig) { r.thumbs.SetPreviewAhead(0, 0) },
		"off the grid":      func(r *wholeRig) { r.thumbs.SetPreviewAhead(0, 65*time.Second) },
		"seek previews off": func(r *wholeRig) { r.thumbs.SetPreviewEnabled(false) },
	} {
		t.Run(name, func(t *testing.T) {
			inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
				change(r)
				r.report(r.source("film", 2*time.Minute), 0)
				if r.working() || r.thumbs.TrickplayAhead() {
					t.Error("still at work")
				}
				r.made(name)
			})
		})
	}
}

// The service is asked twice for a mark at most, and no more for a film that
// gave nothing four times in a row.
func TestWholeFilmGivesUp(t *testing.T) {
	refused := errors.New("refused")
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		r.answer = func(context.Context, time.Duration) (bool, error) { return true, refused }
		src := r.source("film", 6*time.Minute)
		r.report(src, 0)
		r.through()
		r.made("four in a row", minutes(0, 5, 1, 2)...)
		r.report(src, time.Minute)
		r.through()
		r.made("over in this play")
		r.thumbs.CancelTrickplay("film")
		r.report(src, 0)
		r.through()
		r.made("the next play", minutes(0, 5, 1, 2)...)
	})
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		r.answer = func(_ context.Context, at time.Duration) (bool, error) {
			if at == 2*time.Minute || at == 0 {
				return true, refused
			}
			return true, nil
		}
		r.report(r.source("film", 4*time.Minute), 0)
		r.through()
		r.made("a second try at the end", minutes(0, 1, 2, 3, 0, 2)...)
	})
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		var asked atomic.Bool
		r.answer = func(_ context.Context, at time.Duration) (bool, error) {
			if at == 0 {
				return asked.Load(), context.Canceled
			}
			return true, nil
		}
		r.report(r.source("film", 2*time.Minute), 0)
		time.Sleep(10*aheadIdle + time.Second)
		synctest.Wait()
		if got := r.take(); len(got) < 5 {
			t.Errorf("gave way before it asked, and tried %d times only", len(got))
		}
		asked.Store(true)
		r.through()
		r.through()
		r.through()
		r.made("gave way twice", minutes(0, 1, 0)...)
	})
}

// A service that gives nothing says nothing about what is here.
func TestWholeFilmGivesUpAlone(t *testing.T) {
	inWholeBubble(t, 10*time.Second, func(t *testing.T, r *wholeRig) {
		r.answer = func(context.Context, time.Duration) (bool, error) { return true, errors.New("refused") }
		r.report(r.source("film", 6*time.Minute), 0)
		r.through()
		r.made("four in a row", minutes(0, 5, 1, 2)...)
		r.arrive(10, 20)
		r.through()
		r.made("what is here", 10, 20)
	})
}

// Who asks for a frame waits for no other, and the request that was cut short
// for him counts.
func TestWholeFilmGivesWay(t *testing.T) {
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		var waits atomic.Int32
		r.answer = func(ctx context.Context, at time.Duration) (bool, error) {
			waits.Add(1)
			<-ctx.Done()
			return true, ctx.Err()
		}
		src := r.source("film", 3*time.Minute)
		r.report(src, 0)
		r.until("a request", 10*time.Millisecond, func() bool { return waits.Load() == 1 })
		began := time.Now()
		r.request(src, 2*time.Minute)
		if took := time.Since(began); took > r.slow+10*time.Millisecond {
			t.Errorf("who asked waited %s", took)
		}
		r.until("the next request", 10*time.Millisecond, func() bool { return waits.Load() == 2 })
		r.set(func() { r.refused = true })
		time.Sleep(aheadWatch)
		synctest.Wait()
		r.set(func() { r.refused, r.answer = false, nil })
		r.through()
		r.made("each cut short once", minutes(0, 1, 0, 1)...)
	})
}

// Leave can come at any moment and go again, so the worker looks often.
func TestWholeFilmLooksForLeave(t *testing.T) {
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		// Something else needs the server while a frame is being made.
		var waits atomic.Bool
		r.answer = func(ctx context.Context, _ time.Duration) (bool, error) {
			waits.Store(true)
			<-ctx.Done()
			return true, ctx.Err()
		}
		r.report(r.source("film", 2*time.Minute), 0)
		r.until("a request", 10*time.Millisecond, waits.Load)
		r.set(func() { r.refused, r.answer = true, nil })
		time.Sleep(time.Minute)
		synctest.Wait()
		r.made("the one that was cut short", 0)
		r.set(func() { r.refused = false })
		time.Sleep(aheadLeave)
		synctest.Wait()
		if n := len(r.take()); n != 1 {
			t.Errorf("%d frames soon after the server had time again, want 1", n)
		}
	})
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		r.answer = func(_ context.Context, at time.Duration) (bool, error) {
			if at == 0 { // the first frame, so what is on disk is known
				r.set(func() { r.busy["film"] = true })
			}
			return true, nil
		}
		r.report(r.source("film", 2*time.Minute), 0)
		r.until("the first frame", time.Millisecond, func() bool { return len(r.frames("film")) == 1 })
		r.take()
		time.Sleep(3*aheadLeave + time.Millisecond)
		r.set(func() { r.busy["film"] = false })
		time.Sleep(aheadLeave)
		synctest.Wait()
		if n := len(r.take()); n != 1 {
			t.Errorf("%d frames soon after it had leave, want 1", n)
		}
	})
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		r.answer = func(context.Context, time.Duration) (bool, error) { return false, context.Canceled }
		r.report(r.source("film", time.Minute), 0)
		time.Sleep(time.Millisecond) // its arrival cuts the first rest short
		synctest.Wait()
		r.take()
		time.Sleep(3 * aheadLeave)
		synctest.Wait()
		if n := len(r.take()); n != 3 {
			t.Errorf("gave way, and tried %d times more, want 3", n)
		}
	})
}

// A film that will never need the service again is looked at rarely.
func TestWholeFilmLooksRarely(t *testing.T) {
	for name, c := range map[string]struct {
		before func(*wholeRig)
		after  func(*wholeRig)
	}{
		"a source without spare reads": {func(r *wholeRig) { r.never = true }, func(*wholeRig) {}},
		"all frames there, busy":       {func(*wholeRig) {}, func(r *wholeRig) { r.busy["film"] = true }},
		"nothing made yet, busy":       {func(r *wholeRig) { r.busy["film"] = true }, func(*wholeRig) {}},
	} {
		t.Run(name, func(t *testing.T) {
			inWholeBubble(t, 10*time.Second, func(t *testing.T, r *wholeRig) {
				if name != "nothing made yet, busy" {
					r.arrive(10)
				}
				r.set(func() { c.before(r) })
				r.report(r.source("film", 2*time.Minute), 0)
				r.through()
				r.through()
				r.set(func() { c.after(r) })
				was := r.now().idles
				time.Sleep(6 * aheadIdle)
				synctest.Wait()
				if n := r.now().idles - was; n > 7 {
					t.Errorf("%d looks in a minute", n)
				}
			})
		})
	}
}

// Nothing is loaded for frames that nobody here could decode.
func TestWholeFilmOfACodec(t *testing.T) {
	for codec, want := range map[string]int{"h264": 1, "hevc": 1, "av1": 0, "vp9": 0} {
		t.Run(codec, func(t *testing.T) {
			inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
				src := r.source("film", time.Minute)
				src.Info.KeyframesSource = core.KeyframeIndexMP4STSS
				src.Info.Keyframes = []core.KeyframePoint{{SampleSize: 100}}
				video := &src.Info.Streams[0]
				video.Codec, video.PixelFormat, video.PreviewDecoderConfig = codec, "yuv420p", strings.Repeat("x", 40)
				r.answer = func(context.Context, time.Duration) (bool, error) { return true, context.DeadlineExceeded }
				r.report(src, 0)
				r.until("the end", time.Second, func() bool { return r.now().idles > 1 })
				if n := len(r.take()); min(n, 1) != want {
					t.Errorf("%d requests", n)
				}
			})
		})
	}
}

// Off for the whole film alone ends a read for it at once, and nothing else.
func TestWholeFilmOffEndsItsRead(t *testing.T) {
	inWholeBubble(t, 10*time.Second, func(t *testing.T, r *wholeRig) {
		var reads atomic.Int32
		r.answer = func(ctx context.Context, _ time.Duration) (bool, error) {
			reads.Add(1)
			<-ctx.Done()
			reads.Add(-1)
			return true, ctx.Err()
		}
		r.report(r.source("film", 2*time.Minute), 0)
		r.until("a request", 10*time.Millisecond, func() bool { return reads.Load() == 1 })
		r.thumbs.SetPreviewAhead(30*time.Second, time.Minute)
		synctest.Wait()
		if reads.Load() != 1 {
			t.Error("another spacing for what is here ends it")
		}
		r.thumbs.SetPreviewAhead(10*time.Second, 0)
		synctest.Wait()
		if reads.Load() != 0 {
			t.Error("the read goes on")
		}
		r.take()
		r.arrive(10)
		r.through()
		r.made("what is here", 10)
		r.until("a frame in work", time.Millisecond, func() bool { r.arrive(20); return r.now().active == 1 })
		r.thumbs.SetPreviewAhead(10*time.Second, 0)
		r.through()
		r.made("the one in work goes on", 20)
	})
}

// A frame in work when the spacing changes is kept, and the new spacing holds at
// once.
func TestWholeFilmAnotherSpacing(t *testing.T) {
	for _, nearby := range []bool{false, true} {
		inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
			set := func(wide bool) {
				near, whole := time.Duration(0), time.Minute
				if wide {
					whole = 5 * time.Minute
				}
				if nearby {
					near, whole = whole, 0
				}
				r.thumbs.SetPreviewAhead(near, whole)
			}
			if nearby {
				for m := range 7 {
					r.arrive(m * 60)
				}
			}
			set(false)
			r.report(r.source("film", 7*time.Minute), 0)
			r.until("the third frame", time.Millisecond, func() bool {
				return len(r.frames("film")) == 2 && r.now().active == 1
			})
			set(true)
			r.through()
			r.made("the one in work", minutes(0, 5, 1)...)
			if len(r.frames("film")) != 3 {
				t.Errorf("%d frames, want 3", len(r.frames("film")))
			}
			r.thumbs.mu.Lock()
			if title := r.thumbs.ahead.titles["film"]; title.failed+title.spareFailed != 0 {
				t.Error("it counts as failed")
			}
			r.thumbs.mu.Unlock()
			set(false)
			time.Sleep(time.Millisecond)
			synctest.Wait()
			if r.now().active != 1 {
				t.Error("the worker sleeps on")
			}
			r.through()
			r.made("the others", minutes(2, 3, 4, 6)...)
		})
	}
}

// A frame that the store has no room for is as good as none.
func TestWholeFilmWithoutRoom(t *testing.T) {
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		r.thumbs.maxBytes = 1
		r.report(r.source("film", 20*time.Minute), 0)
		r.through()
		r.made("four in a row", minutes(0, 10, 5, 15)...)
	})
}

// Waiting for the service is no work: the server rests for the decoder alone.
func TestWholeFilmRest(t *testing.T) {
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		r.answer = func(context.Context, time.Duration) (bool, error) {
			time.Sleep(time.Hour)
			return true, nil
		}
		r.report(r.source("film", 2*time.Minute), 0)
		r.through()
		r.set(func() {
			if len(r.began) != 2 || r.began[1].Sub(r.began[0]) != time.Hour+(1+aheadRest)*r.slow {
				t.Errorf("began at %v", r.began)
			}
		})
	})
}

// Two viewers of one copy: the frames come through the one whose play is well,
// and neither ends them for the other.
func TestWholeFilmOfTwoViewers(t *testing.T) {
	inWholeBubble(t, 0, func(t *testing.T, r *wholeRig) {
		gone := map[string]bool{}
		viewer := func(name string) core.TrickplaySource {
			src := r.source("film", 6*time.Minute)
			src.InputURL = "http://127.0.0.1/" + name
			src.Current = func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return !gone[name]
			}
			return src
		}
		a, b := viewer("a"), viewer("b")
		one := func(name string) {
			t.Helper()
			r.until("one more frame", 100*time.Millisecond, func() (more bool) {
				r.set(func() { more = len(r.from) != 0 })
				return more
			})
			r.set(func() {
				if r.from[0] != name {
					t.Errorf("asked through %s, want %s", r.from[0], name)
				}
				r.from = nil
			})
		}
		r.set(func() { r.busy["a"], r.busy["b"] = true, true })
		r.report(b, 0)
		r.report(a, 0)
		r.set(func() { delete(r.busy, "b") })
		one("b") // a, who came last, is paused
		r.set(func() { delete(r.busy, "a") })
		one("a")
		r.set(func() { gone["a"] = true })
		one("b")
		r.set(func() { gone["b"] = true })
		time.Sleep(aheadIdle)
		if r.working() {
			t.Error("goes on without a viewer")
		}
	})
}
