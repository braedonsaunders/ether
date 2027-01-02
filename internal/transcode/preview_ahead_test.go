package transcode

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"maps"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

func TestAheadOrder(t *testing.T) {
	sec := func(at ...int) (out []time.Duration) {
		for _, s := range at {
			out = append(out, time.Duration(s)*time.Second)
		}
		return out
	}
	for _, c := range []struct {
		name          string
		missing, want []time.Duration
		position      time.Duration
	}{
		{"nothing", nil, nil, 0},
		{"whole minutes first", sec(0, 10, 20, 30, 40, 50, 60, 70, 120), sec(0, 60, 120, 10, 20, 30, 40, 50, 70), 0},
		{"nearest first, behind the viewer too", sec(0, 60, 120, 180, 240), sec(120, 180, 60, 240, 0), 130 * time.Second},
		{"in front at the same distance", sec(100, 110, 130, 140), sec(130, 110, 140, 100), 120 * time.Second},
	} {
		got := slices.Clone(c.missing)
		aheadOrder(got, c.position)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// aheadRig is a store with its worker in a bubble of its own time: nothing
// waits for real, and after synctest.Wait the worker rests or has ended.
type aheadRig struct {
	t      *testing.T
	thumbs *Thumbnails

	mu      sync.Mutex
	here    map[time.Duration]bool
	broken  map[time.Duration]bool // cannot be made
	lost    map[time.Duration]bool // gone between the look and the read
	refused bool
	asks    int // whether it may work
	parts   int // questions how much is here
	looks   int
	idles   int // the worker found nothing to do
	opened  []time.Duration
	began   []time.Time
	active  int                                 // runs ahead of time at this moment
	decode  func(n int) (leave bool, err error) // the nth decoder, instead of one that works
	decodes int
	hold    bool
	holds   int // runs that wait for their end
	slow    time.Duration
}

func inAheadBubble(t *testing.T, change func(*ThumbOptions), test func(*testing.T, *aheadRig)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		r := &aheadRig{t: t, here: map[time.Duration]bool{}, broken: map[time.Duration]bool{}, lost: map[time.Duration]bool{}, slow: time.Second}
		o := ThumbOptions{Runner: r, FFmpeg: "ffmpeg", OnDemand: true, Logger: testLogger(t), CacheDir: t.TempDir()}
		o.Ahead = PreviewAhead{
			Spacing: 10 * time.Second,
			MayWork: func(*core.StreamInfo) bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.asks++
				return !r.refused
			},
			HeldParts: func(string) int {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.parts++
				return len(r.here)
			},
			Held: func(string) (func(time.Duration) bool, bool) {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.looks++
				return func(at time.Duration) bool {
					r.mu.Lock()
					defer r.mu.Unlock()
					return r.here[at]
				}, false
			},
			HeldInput: func(_ context.Context, _ string, at time.Duration) (string, func(), error) {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.opened, r.began = append(r.opened, at), append(r.began, time.Now())
				if r.lost[at] {
					delete(r.here, at)
				}
				if r.broken[at] || r.lost[at] {
					return "", nil, core.ErrNotAvailable
				}
				return "http://127.0.0.1/clip", func() {}, nil
			},
			Idle: func() { r.set(func() { r.idles++ }) },
		}
		if change != nil {
			change(&o)
		}
		r.thumbs = NewThumbnails(o)
		defer func() { _ = r.thumbs.Close() }()
		test(t, r)
	})
}

func (*aheadRig) Start(Command) (Process, error) {
	return nil, errors.New("previews only run to their end")
}

func (r *aheadRig) Run(ctx context.Context, cmd Command) error {
	if !cmd.PreviewPriority {
		r.t.Error("a preview ran at an ordinary priority")
	}
	ahead := strings.Contains(strings.Join(cmd.Args, " "), "ether-preview-ahead-")
	r.mu.Lock()
	if ahead {
		if r.active++; r.active > 1 {
			r.t.Error("two frames ahead of time at once")
		}
		defer r.set(func() { r.active-- })
	}
	hold, slow := r.hold, r.slow/2 // two runs make a frame
	if r.hold = false; hold {
		r.holds++
	}
	r.mu.Unlock()
	if hold {
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(slow):
	}
	out := cmd.Args[len(cmd.Args)-1]
	body := []byte{1}
	if filepath.Ext(out) == ".jpg" {
		r.mu.Lock()
		decode, n := r.decode, r.decodes
		if decode != nil {
			r.decodes++
		}
		r.mu.Unlock()
		if decode != nil {
			leave, err := decode(n)
			if leave {
				err = errors.Join(err, os.WriteFile(out, grayJPEG(r.t, 50), 0600))
			}
			return err
		}
		body = grayJPEG(r.t, 200)
		if ahead {
			body = grayJPEG(r.t, 50)
		}
	}
	var err error
	for i, arg := range cmd.Args { // one run can make several
		if filepath.IsAbs(arg) && filepath.Ext(arg) == filepath.Ext(out) && cmd.Args[max(0, i-1)] != "-i" {
			err = errors.Join(err, os.WriteFile(arg, body, 0600))
		}
	}
	return err
}

func grayJPEG(t *testing.T, y uint8) []byte {
	img := image.NewGray(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = color.Gray{Y: y}.Y
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, nil); err != nil {
		t.Error(err)
	}
	return out.Bytes()
}

func (r *aheadRig) set(change func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
}

// aheadCounts is what the rig has counted. The worker counts on while a test looks.
type aheadCounts struct{ asks, parts, looks, idles, active, decodes, holds, opened int }

func (r *aheadRig) now() aheadCounts {
	r.mu.Lock()
	defer r.mu.Unlock()
	return aheadCounts{r.asks, r.parts, r.looks, r.idles, r.active, r.decodes, r.holds, len(r.opened)}
}

func (r *aheadRig) arrive(at ...int) {
	r.set(func() {
		for _, at := range seconds(at...) {
			r.here[at] = true
		}
	})
}

func (r *aheadRig) source(key string, duration time.Duration) core.TrickplaySource {
	return core.TrickplaySource{ReleaseID: key, InputURL: "http://127.0.0.1/" + key, Info: core.MediaInfo{
		Duration: duration, KeyframesSource: core.KeyframeIndexMKVCues, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}}
}

// keyframes gives the title one every d.
func keyframesEvery(src *core.TrickplaySource, d time.Duration) {
	for at := time.Duration(0); at < src.Info.Duration; at += d {
		src.Info.Keyframes = append(src.Info.Keyframes, core.KeyframePoint{Time: at, Offset: int64(at)})
	}
}

// report is what playback says every ten seconds.
func (r *aheadRig) report(src core.TrickplaySource, position time.Duration) {
	src.AvailableUntil = position
	r.thumbs.EnsureTrickplay(context.Background(), src)
	synctest.Wait()
}

// until lets time pass, twelve hours at most.
func (r *aheadRig) until(what string, step time.Duration, done func() bool) {
	r.t.Helper()
	for end := time.Now().Add(12 * time.Hour); ; time.Sleep(step) {
		synctest.Wait()
		if done() {
			return
		}
		if time.Now().After(end) {
			r.t.Fatal("no end to waiting for " + what)
		}
	}
}

// through lets the worker go on until it finds nothing to do, once more at
// least.
func (r *aheadRig) through() {
	r.t.Helper()
	synctest.Wait()
	was := r.now().idles
	r.until("the worker to be through", 100*time.Millisecond, func() bool { return r.now().idles != was })
}

// request asks for a frame as an app does, and waits for it.
func (r *aheadRig) request(src core.TrickplaySource, at time.Duration) {
	src.Request = &core.TrickplayRequest{Start: at, Slots: 1}
	r.thumbs.RequestTrickplay(context.Background(), src)
	r.until("the asked frame", 10*time.Millisecond, func() bool { return r.thumbs.isIdle(src.ReleaseID) })
}

// working tells whether there is a worker, and checks that one that has ended
// left nothing behind.
func (r *aheadRig) working() bool {
	r.t.Helper()
	synctest.Wait()
	r.thumbs.mu.Lock()
	defer r.thumbs.mu.Unlock()
	a := &r.thumbs.ahead
	if !a.working && (len(a.titles) != 0 || len(a.parting) != 0 || a.key != "") {
		r.t.Errorf("left behind: %d titles, %d to save, %q in work", len(a.titles), len(a.parting), a.key)
	}
	return a.working
}

func (r *aheadRig) take() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	opened := r.opened
	r.opened, r.began = nil, nil
	return opened
}

func (r *aheadRig) made(what string, at ...int) {
	r.t.Helper()
	if got, want := r.take(), seconds(at...); !slices.Equal(got, want) {
		r.t.Errorf("%s: made %v, want %v", what, got, want)
	}
}

func (r *aheadRig) frames(key string) map[time.Duration][]byte {
	r.thumbs.mu.Lock()
	defer r.thumbs.mu.Unlock()
	out := map[time.Duration][]byte{}
	if entry := r.thumbs.entries[key]; entry != nil {
		for at, frame := range entry.frames {
			out[at] = frame
		}
	}
	return out
}

// pushOut makes the store drop every title it may from memory.
func (r *aheadRig) pushOut() {
	r.thumbs.mu.Lock()
	defer r.thumbs.mu.Unlock()
	most := r.thumbs.maxReleases
	r.thumbs.maxReleases = 0
	r.thumbs.evictLocked("")
	r.thumbs.maxReleases = most
}

// saved counts the frames on disk.
func (r *aheadRig) saved(key string) int {
	bif, err := r.thumbs.readPreview(r.thumbs.previewFile(key, false))
	if err != nil {
		r.t.Error(err)
	}
	if bif == nil {
		return 0
	}
	return bif.Len()
}

func seconds(at ...int) (out []time.Duration) {
	for _, s := range at {
		out = append(out, time.Duration(s)*time.Second)
	}
	return out
}

func TestAheadMakesWhatIsHere(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		src := r.source("film", 3*time.Minute)
		keyframesEvery(&src, 20*time.Second) // two marks each show the same one
		r.report(src, 0)
		if r.thumbs.frameCount("film") != -1 {
			t.Error("a title takes a place in memory without a frame")
		}
		r.made("nothing here")
		r.arrive(0, 10, 20, 30, 60, 70, 80)
		r.through()
		r.set(func() {
			for i := 1; i < len(r.began); i++ {
				if rest := r.began[i].Sub(r.began[i-1]) - r.slow; rest < 4*r.slow {
					t.Errorf("rested %s after a frame that took %s", rest, r.slow)
				}
			}
		})
		r.made("some here", 0, 60, 20, 80)
		frames := r.frames("film")
		for _, at := range seconds(0, 10, 20, 30, 60, 70, 80, 90) {
			if len(frames[at]) == 0 {
				t.Errorf("no frame at %s", at)
			}
		}
		if len(frames) != 8 {
			t.Errorf("%d frames", len(frames))
		}
		if state, ok := r.thumbs.TrickplayState("film", src.Info.Duration); !ok || state.Generating {
			t.Errorf("state %+v, %v: apps must not wait for these", state, ok)
		}
		// The next play finds them on disk.
		_ = r.thumbs.Close()
		r.thumbs = NewThumbnails(ThumbOptions{Runner: r, FFmpeg: "ffmpeg", OnDemand: true, Logger: testLogger(t), CacheDir: r.thumbs.cacheDir, Ahead: r.thumbs.ahead.PreviewAhead})
		r.arrive(100)
		r.report(src, 0)
		r.through()
		r.made("the next play", 100)
	})
}

// Whoever has it off pays nothing: no worker, no look at what is here.
func TestAheadOffCostsNothing(t *testing.T) {
	inAheadBubble(t, func(o *ThumbOptions) { o.Ahead.Spacing = 0 }, func(t *testing.T, r *aheadRig) {
		r.arrive(0, 10, 20, 30, 40, 50, 60)
		src := r.source("film", 70*time.Second)
		off := func(what string) {
			t.Helper()
			asks, parts, looks := r.now().asks, r.now().parts, r.now().looks
			if r.thumbs.TrickplayAhead() {
				t.Errorf("%s: wants reports", what)
			}
			r.report(src, 0)
			if r.working() || r.now().asks != asks || r.now().parts != parts || r.now().looks != looks {
				t.Errorf("%s: worker %v, %d looks", what, r.working(), r.now().looks-looks)
			}
		}
		off("off")

		// On during a play, from the next report on.
		r.thumbs.SetPreviewAhead(time.Minute)
		r.report(src, 0)
		r.through()
		r.made("every minute", 0, 60)
		r.thumbs.SetPreviewAhead(30 * time.Second)
		r.through()
		r.made("every 30 seconds", 30)
		r.thumbs.SetPreviewAhead(0)
		if r.working() || len(r.frames("film")) != 3 {
			t.Errorf("%d frames after it was switched off, want 3", len(r.frames("film")))
		}
		off("off again")

		// Without seek previews the setting does nothing.
		r.thumbs.SetPreviewEnabled(false)
		r.thumbs.SetPreviewAhead(10 * time.Second)
		off("seek previews off")
		r.thumbs.SetPreviewEnabled(true)
		r.report(src, 0)
		r.through()
		r.made("both on", 10, 20, 40, 50)
		r.thumbs.SetPreviewEnabled(false)
		off("seek previews off again")

		// A spacing between the cells of the sheets would make frames nobody finds.
		r.thumbs.SetPreviewEnabled(true)
		r.thumbs.SetPreviewAhead(15 * time.Second)
		off("off the grid")
	})
}

func TestAskedFrameEndsAheadFrame(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		r.arrive(0, 10)
		r.set(func() { r.hold = true })
		src := r.source("film", time.Minute)
		keyframesEvery(&src, 20*time.Second)
		r.report(src, 0)
		if r.now().holds != 1 {
			t.Fatal("no frame in work")
		}
		began := time.Now()
		r.request(r.source("other", time.Minute), 20*time.Second)
		if took := time.Since(began); took > 5*r.slow || len(r.frames("other")[20*time.Second]) == 0 {
			t.Errorf("the asked frame took %s", took)
		}
		// The frame that gave way gets another try, an asked one stays as it is.
		r.request(src, 10*time.Second)
		r.request(src, 30*time.Second)
		asked := r.frames("film")
		if len(asked[0]) == 0 || len(asked[30*time.Second]) == 0 {
			t.Fatal("no asked frames")
		}
		r.take()
		r.arrive(20) // the keyframe that 30 s shows as well
		r.through()
		r.made("beside asked frames", 20)
		for at, frame := range r.frames("film") {
			if was := asked[at]; was != nil && !bytes.Equal(was, frame) {
				t.Errorf("the asked frame at %s was replaced", at)
			}
		}

		// None starts while an asked one runs or waits, and nothing is looked at.
		r.set(func() { r.hold = true })
		src.Request = &core.TrickplayRequest{Start: 50 * time.Second, Slots: 1}
		r.thumbs.RequestTrickplay(t.Context(), src)
		synctest.Wait()
		looks, asks := r.now().looks, r.now().asks
		r.arrive(40)
		src.Request = nil
		r.report(src, 10*time.Second)
		r.through()
		r.made("while an asked frame is made")
		if r.now().looks != looks || r.now().asks != asks {
			t.Errorf("%d looks and %d questions beside an asked frame", r.now().looks-looks, r.now().asks-asks)
		}
	})
}

// There is one worker for the whole server, however many play.
func TestAheadOneFrameAtATime(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		r.arrive(0)
		r.set(func() { r.hold = true })
		for range 3 {
			r.report(r.source("a", time.Minute), 0)
			r.report(r.source("b", time.Minute), 0)
		}
		r.made("two titles", 0)
	})
}

// The title in work is in use, though no asked job runs for it.
func TestAheadTitleStaysInMemory(t *testing.T) {
	inAheadBubble(t, func(o *ThumbOptions) { o.MaxReleases = 1 }, func(t *testing.T, r *aheadRig) {
		_, done, ok := r.thumbs.claimAhead("film", time.Minute)
		if !ok {
			t.Fatal("no claim")
		}
		defer done()
		r.request(r.source("other", time.Minute), 0)
		if r.thumbs.frameCount("film") < 0 {
			t.Error("another title pushed it out")
		}
	})
}

// The end of a play, the switch and the end of the server end the worker at
// once, whatever it does then, and what it made is saved.
func TestAheadEndsAtOnce(t *testing.T) {
	for _, how := range []struct {
		name string
		end  func(*aheadRig)
	}{
		{"last viewer stopped", func(r *aheadRig) { r.thumbs.CancelTrickplay("film") }},
		{"last viewer lost", func(r *aheadRig) { r.thumbs.LeaveTrickplayAhead("film") }},
		{"switched off", func(r *aheadRig) { r.thumbs.SetPreviewAhead(0) }},
		{"seek previews off", func(r *aheadRig) { r.thumbs.SetPreviewEnabled(false) }},
		{"server ends", func(r *aheadRig) { _ = r.thumbs.Close() }},
	} {
		for _, when := range []string{"a frame in work", "the rest after a frame", "nothing to do"} {
			t.Run(how.name+" with "+when, func(t *testing.T) {
				inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
					r.arrive(0)
					src := r.source("film", time.Minute)
					r.report(src, 0)
					switch when {
					case "a frame in work":
						r.through()
						r.arrive(10)
						r.set(func() { r.hold = true })
						r.until("a frame in work", 100*time.Millisecond, func() bool { return r.now().holds != 0 })
					case "the rest after a frame":
						time.Sleep(r.slow + time.Millisecond)
						r.arrive(10)
					default:
						r.through()
					}
					if len(r.frames("film")) != 1 || r.saved("film") != 0 {
						t.Fatalf("%d frames, %d saved before the end", len(r.frames("film")), r.saved("film"))
					}
					began := time.Now()
					how.end(r)
					if r.working() || time.Since(began) != 0 {
						t.Error("the worker goes on")
					}
					if len(r.frames("film")) != 1 || r.saved("film") != 1 {
						t.Errorf("%d frames, %d saved, want the one from before", len(r.frames("film")), r.saved("film"))
					}
				})
			})
		}
	}
	t.Run("source gone", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			gone := false
			src := r.source("film", time.Minute)
			src.Current = func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return !gone
			}
			r.arrive(0)
			r.report(src, 0)
			r.through()
			r.take()
			r.arrive(10)
			r.set(func() { gone = true })
			time.Sleep(aheadIdle)
			if r.working() || r.saved("film") != 1 {
				t.Errorf("goes on without its source, %d saved", r.saved("film"))
			}
			r.made("from a source that is gone")
		})
	})
}

// A frame that cannot be made costs one try in a play and says nothing about
// the title.
func TestAheadFailures(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		r.arrive(0, 10)
		r.set(func() { r.broken[0] = true })
		src := r.source("film", 2*time.Minute)
		r.report(src, 0)
		r.through()
		r.report(src, 10*time.Second)
		r.through()
		r.made("one broken", 0, 10)
		if r.thumbs.TrickplayFailed("film", &core.TrickplayRequest{Slots: 1}) || !r.thumbs.TrickplayAvailable("film") {
			t.Error("the title counts as failed")
		}
		// Gone between the look and the read: when it is here again it is made.
		r.arrive(20)
		r.set(func() { r.lost[20*time.Second] = true })
		r.through()
		r.made("lost", 20)
		r.set(func() { clear(r.lost) })
		r.report(src, 20*time.Second)
		r.through()
		r.made("not here again")
		r.arrive(20)
		r.through()
		r.made("here again", 20)
		// A title that has given frames is not given up.
		r.set(func() {
			for at := time.Duration(0); at < src.Info.Duration; at += 10 * time.Second {
				r.broken[at] = true
			}
		})
		r.arrive(30, 40, 50, 60, 70, 80)
		r.through()
		r.made("all broken", 60, 30, 40, 50, 70, 80)
		// Another play tries again.
		r.thumbs.CancelTrickplay("film")
		r.set(func() { clear(r.broken) })
		r.report(src, 0)
		r.through()
		r.made("the next play", 0, 60, 30, 40, 50, 70, 80)
	})
	// FFmpeg can fail and still leave a picture behind, half of it gray.
	for _, c := range []struct {
		name   string
		decode func(n int) (bool, error)
	}{
		{"a decoder that fails leaves a picture", func(int) (bool, error) { return true, errors.New("damaged") }},
		{"the first decoder leaves one, the next gives none", func(n int) (bool, error) {
			if n == 0 {
				return true, errors.New("damaged")
			}
			return false, nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
				r.arrive(0)
				r.decode = c.decode
				src := r.source("film", time.Minute)
				keyframesEvery(&src, 10*time.Second)
				r.report(src, 0)
				r.through()
				if n := len(r.frames("film")); n != 0 || r.now().decodes < 2 {
					t.Errorf("%d pictures stored after %d decoders", n, r.now().decodes)
				}
			})
		})
	}
	t.Run("nothing works", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			for at := range 12 {
				r.arrive(at * 10)
				r.set(func() {
					r.broken[time.Duration(at)*10*time.Second] = at > 1
					r.lost[time.Duration(at)*10*time.Second] = at < 2
				})
			}
			src := r.source("film", 2*time.Minute)
			r.report(src, 0)
			r.through()
			r.made("four failures, and one that says nothing", 0, 60, 10, 20, 30, 40)
			looks := r.now().looks
			r.arrive(0, 10)
			r.report(src, 10*time.Second)
			r.through()
			if r.now().looks != looks {
				t.Error("still looks at a title that gives nothing")
			}
		})
	})
}

// The conversions decide whether a frame may be made. Without leave nothing is
// looked at, and a frame in work ends within one look.
func TestAheadLeavesRoomForConversions(t *testing.T) {
	m := &Manager{cfg: config.Transcode{}}
	inAheadBubble(t, func(o *ThumbOptions) {
		ask := o.Ahead.MayWork
		o.Ahead.MayWork = func(video *core.StreamInfo) bool { return ask(video) && m.roomForPreviewAhead(false) }
	}, func(t *testing.T, r *aheadRig) {
		convert := func() func() {
			t.Helper()
			_, release, err := m.AcquireTranscodeSlot(t.Context(), SlotViewer)
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		r.arrive(0)
		r.set(func() { r.hold = true })
		src := r.source("film", time.Minute)
		r.report(src, 0)
		if r.now().holds != 1 || m.VideoEncoderBusy("") || m.EncodingCount() != 0 || m.LocalEncodingCount() != 0 {
			t.Fatalf("%d in work: counts as %d conversions", r.now().holds, m.EncodingCount())
		}
		release := convert()
		time.Sleep(aheadWatch)
		synctest.Wait()
		if r.now().active != 0 || len(r.frames("film")) != 0 {
			t.Errorf("%d in work beside a conversion, %d frames", r.now().active, len(r.frames("film")))
		}
		looks, opened := r.now().looks, r.now().opened
		r.report(src, 10*time.Second)
		asks := r.now().asks
		time.Sleep(time.Minute)
		synctest.Wait()
		if r.now().looks != looks || r.now().opened != opened {
			t.Errorf("%d looks, %d tries beside a conversion", r.now().looks-looks, r.now().opened-opened)
		}
		if n := r.now().asks - asks; n > 6 {
			t.Errorf("%d questions in a minute without a frame in work", n)
		}
		release()
		r.take()
		r.through()
		r.made("after the conversion", 0)
	})
}

// A look costs something. Without anything new there is none.
func TestAheadLooksOnlyForSomethingNew(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		src := r.source("film", time.Minute)
		r.arrive(0)
		r.report(src, 0)
		r.through()
		looks, asks := r.now().looks, r.now().asks
		time.Sleep(time.Hour)
		synctest.Wait()
		if r.now().looks != looks || r.now().asks != asks {
			t.Errorf("paused for an hour: %d more looks, %d questions", r.now().looks-looks, r.now().asks-asks)
		}
		for range 5 {
			r.report(src, 0)
		}
		r.through()
		if r.now().looks != looks {
			t.Errorf("%d looks for the same report", r.now().looks-looks)
		}
		r.report(src, 10*time.Second)
		r.through()
		if r.now().looks != looks+1 {
			t.Errorf("%d looks for another position, want 1", r.now().looks-looks)
		}
		r.arrive(20)
		r.through()
		r.made("more here", 0, 20)

		// Until the index is known nothing is tried.
		other := r.source("other", time.Minute)
		other.Info.KeyframesSource = ""
		looks = r.now().looks
		r.report(other, 0)
		r.through()
		if r.now().looks != looks || r.thumbs.frameCount("other") != -1 {
			t.Error("looked at a title without an index")
		}
		r.made("without an index")
		r.report(r.source("other", time.Minute), 0)
		r.through()
		r.made("with an index", 0, 20)
	})
}

func TestAheadViewersTakeTurns(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		var order []string
		open := r.thumbs.ahead.HeldInput
		r.thumbs.ahead.HeldInput = func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
			order = append(order, strings.TrimPrefix(input, "http://127.0.0.1/"))
			r.pushOut() // each time the other one
			return open(ctx, input, at)
		}
		r.set(func() { r.refused = true })
		a, b := r.source("a", time.Minute), r.source("b", time.Minute)
		r.report(a, 0)
		r.report(b, 0)
		r.set(func() { r.refused = false })
		r.arrive(0, 10, 20)
		r.through()
		if len(order) != 6 || order[0] == order[1] || order[2] == order[3] || order[4] == order[5] {
			t.Errorf("order %v", order)
		}
		// Both viewers' frames are there in the end.
		r.thumbs.CancelTrickplay("a")
		r.thumbs.CancelTrickplay("b")
		if r.working() || r.saved("a") != 3 || r.saved("b") != 3 {
			t.Errorf("saved %d and %d frames", r.saved("a"), r.saved("b"))
		}
	})
}

// Whatever pushes a title out of memory, and whoever comes back to it, its
// frames are not lost.
func TestAheadFramesAreNotLost(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		src := r.source("film", time.Minute)
		r.arrive(0, 10)
		r.report(src, 0)
		r.through()
		r.pushOut()
		if r.thumbs.frameCount("film") >= 0 {
			t.Fatal("still in memory")
		}
		synctest.Wait()
		if n := r.saved("film"); n != 2 {
			t.Errorf("%d of 2 frames saved when it was pushed out", n)
		}
		// The play goes on, and finds them there.
		r.take()
		r.arrive(20)
		r.report(src, 10*time.Second)
		r.through()
		r.made("after it was pushed out", 20)
		if n := len(r.frames("film")); n != 3 {
			t.Errorf("%d frames in memory, want 3", n)
		}
		// Without its file they are made again.
		r.thumbs.CancelTrickplay("film")
		synctest.Wait()
		r.report(src, 0)
		r.pushOut()
		if err := os.Remove(r.thumbs.previewFile("film", false)); err != nil {
			t.Fatal(err)
		}
		r.report(src, 20*time.Second)
		r.through()
		r.made("lost with their file", 0, 20, 10)
	})
	t.Run("made again in the same play when they could not be saved", func(t *testing.T) {
		inAheadBubble(t, func(o *ThumbOptions) {
			o.PreviewDisk = NewPreviewDisk(o.CacheDir, 0, 0)
		}, func(t *testing.T, r *aheadRig) {
			r.arrive(0, 10)
			r.report(r.source("film", time.Minute), 0)
			r.through()
			r.made("at first", 0, 10)
			r.pushOut()
			r.report(r.source("film", time.Minute), 10*time.Second)
			r.through()
			r.made("after they were lost", 0, 10)
		})
	})
	t.Run("a title comes back while another is saved", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			r.arrive(0)
			r.report(r.source("a", time.Minute), 0)
			r.report(r.source("b", time.Minute), 0)
			r.through()
			// Both plays end and both titles are pushed out before the worker
			// can do anything.
			r.thumbs.saveMu.Lock()
			r.thumbs.mu.Lock()
			most := r.thumbs.maxReleases
			r.thumbs.maxReleases = 0
			r.thumbs.ahead.leaveAllLocked()
			r.thumbs.evictLocked("")
			r.thumbs.maxReleases = most
			r.thumbs.mu.Unlock()
			first := ""
			for ; first == ""; runtime.Gosched() {
				r.thumbs.mu.Lock()
				first = r.thumbs.ahead.key
				r.thumbs.mu.Unlock()
			}
			other := map[string]string{"a": "b", "b": "a"}[first]
			r.thumbs.SetTrickplayFallback(other, grayJPEG(t, 90))
			r.thumbs.saveMu.Unlock()
			if r.working() || r.saved("a") != 1 || r.saved("b") != 1 {
				t.Errorf("saved %d and %d frames, want 1 each", r.saved("a"), r.saved("b"))
			}
		})
	})
	t.Run("the last play ends while another title is saved", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			r.arrive(0)
			r.report(r.source("a", time.Minute), 0)
			r.report(r.source("b", time.Minute), 0)
			r.through()
			r.thumbs.saveMu.Lock()
			r.thumbs.LeaveTrickplayAhead("a")
			for saving := false; !saving; runtime.Gosched() {
				r.thumbs.mu.Lock()
				saving = r.thumbs.ahead.key == "a"
				r.thumbs.mu.Unlock()
			}
			r.thumbs.LeaveTrickplayAhead("b")
			r.thumbs.saveMu.Unlock()
			if r.working() || r.saved("a") != 1 || r.saved("b") != 1 {
				t.Errorf("saved %d and %d frames, want 1 each", r.saved("a"), r.saved("b"))
			}
		})
	})
	t.Run("a new play before the worker has settled the last one", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			src := r.source("film", time.Minute)
			r.arrive(0, 10, 20)
			r.report(src, 0)
			r.through()
			before, _ := r.thumbs.TrickplayState("film", src.Info.Duration)
			// Both under the lock, so that the worker sees only the new play.
			r.thumbs.mu.Lock()
			r.thumbs.ahead.leaveLocked("film")
			r.thumbs.ahead.titles["film"] = &aheadTitle{src: src, tried: map[time.Duration]bool{}}
			r.thumbs.mu.Unlock()
			time.Sleep(aheadSave + aheadIdle)
			synctest.Wait()
			after, _ := r.thumbs.TrickplayState("film", src.Info.Duration)
			if r.saved("film") != 3 || after.Revision == before.Revision {
				t.Errorf("%d of 3 frames saved, told of revision %d after %d", r.saved("film"), after.Revision, before.Revision)
			}
		})
	})
}

// Every change that apps are told of makes them load their sheets again, and
// every save writes all frames of the title.
func TestAheadTellsAndSavesRarely(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		r.slow = 5 * time.Second // with its rest a frame takes 25 seconds
		src := r.source("film", 20*time.Minute-10*time.Second)
		for at := range 119 {
			r.arrive(at * 10)
		}
		type told struct {
			revision uint64
			coverage time.Duration
			slots    int
		}
		now := func() told {
			state, _ := r.thumbs.TrickplayState("film", src.Info.Duration)
			slots := 0
			for _, b := range state.Slots {
				slots += bits.OnesCount8(b)
			}
			return told{state.Revision, state.CoverageUntil, slots}
		}
		var last told
		var file os.FileInfo
		var at time.Time
		tellings, saves, began := 0, 0, time.Now()
		r.report(src, 0)
		r.until("all frames", time.Second, func() bool {
			if state := now(); state != last {
				if state.revision == last.revision {
					t.Errorf("tells of %s without a new revision", state.coverage)
				}
				if tellings > 0 && time.Since(at) < aheadAnnounce {
					t.Errorf("told again after %s", time.Since(at))
				}
				tellings, last, at = tellings+1, state, time.Now()
			}
			if info, err := os.Stat(r.thumbs.previewFile("film", false)); err == nil && (file == nil || !os.SameFile(info, file)) {
				saves, file = saves+1, info
			}
			return r.now().idles != 0
		})
		took := time.Since(began)
		if n := len(r.take()); n != 119 {
			t.Fatalf("%d frames", n)
		}
		if limit := int(took/time.Minute) + 1; tellings > limit || tellings < limit/3 {
			t.Errorf("told %d times in %s", tellings, took)
		}
		if limit := int(took / (5 * time.Minute)); saves > limit || saves < limit/2 {
			t.Errorf("%d saves in %s", saves, took)
		}
		// The last frames are told of and saved when the play ends.
		r.thumbs.CancelTrickplay("film")
		if r.working() || now() == last || now().coverage != src.Info.Duration || now().slots != 119 || r.saved("film") != 119 {
			t.Errorf("told of %v, %d saved", now(), r.saved("film"))
		}
	})
}

// An app that asks gets what is there, also what it was not told of. A frame
// that somebody asked for is told of at once, with all the others.
func TestAheadAskedSheetIsUpToDate(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		src := r.source("film", time.Minute)
		r.arrive(0, 10, 20)
		r.report(src, 0)
		r.through()
		state, _ := r.thumbs.TrickplayState("film", src.Info.Duration)
		sheet, _ := r.thumbs.TrickplaySheetSnapshot("film", src.Info.Duration, 0, 3)
		if state.CoverageUntil != 10*time.Second || sheet.State.CoverageUntil != 30*time.Second || sheet.Fallback || sheet.State.Revision == state.Revision ||
			!bytes.Equal(state.Slots, []byte{1}) || !bytes.Equal(sheet.State.Slots, []byte{7}) {
			t.Errorf("told of %s in revision %d, a sheet has %s in revision %d", state.CoverageUntil, state.Revision, sheet.State.CoverageUntil, sheet.State.Revision)
		}
		if again, _ := r.thumbs.TrickplayState("film", src.Info.Duration); again.Revision != state.Revision {
			t.Error("a sheet makes apps load their sheets again")
		}
		// Somebody points at one that was not told yet: no frame has to be made.
		pointed := src
		pointed.Request = &core.TrickplayRequest{Start: 20 * time.Second, Slots: 1, Pointed: true}
		r.thumbs.RequestTrickplay(context.Background(), pointed)
		if state, _ = r.thumbs.TrickplayState("film", src.Info.Duration); !bytes.Equal(state.Slots, []byte{7}) || !r.thumbs.isIdle("film") {
			t.Errorf("told of %v, somebody points at the third", state.Slots)
		}
		r.request(src, 30*time.Second)
		if state, _ = r.thumbs.TrickplayState("film", src.Info.Duration); state.CoverageUntil != 40*time.Second {
			t.Errorf("told of %s after an asked frame", state.CoverageUntil)
		}
	})
}

// Who may work beside what, asked of the converter itself.
func TestRoomForPreviewsAhead(t *testing.T) {
	hold := func(p SlotPriority) func(*testing.T, *Manager) {
		return func(t *testing.T, m *Manager) {
			_, release, err := m.AcquireTranscodeSlot(t.Context(), p)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}
	}
	session := func(speedKnown bool) func(*testing.T, *Manager) {
		return func(_ *testing.T, m *Manager) {
			life := &encoderLifetime{m: m}
			life.encoding.Store(true)
			life.speedKnown.Store(speedKnown)
			m.encoders = map[*encoderLifetime]struct{}{life: {}}
		}
	}
	for _, c := range []struct {
		name          string
		limit         int
		busy          func(*testing.T, *Manager)
		noChip, chips bool // room without a graphics chip, and with one
	}{
		{"nothing, without a limit", 0, func(*testing.T, *Manager) {}, true, true},
		{"nothing, one place", 1, func(*testing.T, *Manager) {}, true, true},
		{"a film whose speed is known", 0, session(true), false, true},
		{"a film on the only place", 1, session(true), false, false},
		{"a film that the processor converts", 0, func(t *testing.T, m *Manager) {
			session(true)(t, m)
			m.processorWork.Store(1)
		}, false, false},
		{"a download that the processor converts", 0, func(t *testing.T, m *Manager) {
			hold(SlotBackground)(t, m)
			m.processorWork.Store(1)
		}, false, false},
		{"a video whose speed nobody knows", 0, session(false), false, false},
		{"a live channel", 0, hold(SlotViewer), false, false},
		{"a channel that is made ready", 0, hold(SlotLivePrep), false, false},
		{"a download", 0, hold(SlotBackground), false, true},
		{"work for another server", 0, func(t *testing.T, m *Manager) {
			release, err := m.AcquireRemoteSlot(t.Context(), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}, false, false},
		{"a check that has the machine to itself", 0, func(t *testing.T, _ *Manager) {
			_, finish := WaitForIdleAnalysis(t.Context())
			t.Cleanup(func() { finish() })
		}, false, false},
		{"a film that has fallen behind", 0, func(t *testing.T, m *Manager) {
			session(true)(t, m)
			m.encodeBehindAt.Store(m.now().UnixNano())
		}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newTestManager(t, newFakeRunner(), config.Transcode{MaxTranscodes: c.limit})
			c.busy(t, m)
			if got := m.roomForPreviewAhead(false); got != c.noChip {
				t.Errorf("without a chip: %v", got)
			}
			if got := m.roomForPreviewAhead(true); got != c.chips {
				t.Errorf("with a chip: %v", got)
			}
			if c.name == "nothing, without a limit" && !m.MayPreviewAhead(&core.StreamInfo{Width: 1920, Height: 1080}) {
				t.Error("no room on an idle server")
			}
			m.mu.Lock()
			m.encoders = nil
			m.mu.Unlock()
		})
	}
}

// "Automatic" has no limit for a card. Previews keep to the number that a
// processor would get, also those nobody has asked for.
func TestAheadOnACardWithoutALimit(t *testing.T) {
	m := newTestManager(t, newFakeRunner(), config.Transcode{HWAccel: "auto", MaxTranscodes: config.AutomaticTranscodes})
	if m.VideoEncoderLimit() != 0 {
		t.Fatal("the card has a limit")
	}
	number := automaticEncoderLimit(false, hoststat.CPUAllowance().Cores)
	m.encoders = map[*encoderLifetime]struct{}{}
	for n := range number + 1 {
		if got, want := m.roomForPreviewAhead(true), n < number; got != want {
			t.Errorf("room beside %d films that keep up: %v", n, got)
		}
		life := &encoderLifetime{m: m}
		life.encoding.Store(true)
		life.speedKnown.Store(true)
		m.encoders[life] = struct{}{}
	}
	m.encoders = nil
}

func TestPreviewAheadFits(t *testing.T) {
	hd, uhd := &core.StreamInfo{Width: 1920, Height: 1080}, &core.StreamInfo{Width: 3840, Height: 2160}
	if !previewAheadFits(true, hd) || previewAheadFits(true, uhd) || !previewAheadFits(false, uhd) {
		t.Error("a large video fits only a server with enough memory")
	}
}

// A conversion counts as one that keeps up only once its speed is measured.
func TestConversionSpeedKnown(t *testing.T) {
	const second = time.Second
	f := newEncodeSpeedFixture(core.ProtocolHLS)
	life := &encoderLifetime{}
	life.encoding.Store(true)
	f.s.encoder, f.s.m.encoders = life, map[*encoderLifetime]struct{}{life: {}}
	room := func(what string, want bool) {
		t.Helper()
		if got := f.s.m.roomForPreviewAhead(true); got != want {
			t.Errorf("%s: %v", what, got)
		}
	}
	room("started", false)
	f.sample(2*second, 4*second)
	room("one report", false)
	f.sample(4*second, 8*second)
	room("measured", true)

	m := newTestManager(t, newFakeRunner(), config.Transcode{})
	s := startSession(t, m, transcodeRequest(t, "film"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil || s.encoder.speedKnown.Load() {
		t.Error("a new run counts as measured")
	}
	s.encoder.speedKnown.Store(true)
	s.stopCurrentRunLocked()
	if s.encoder.speedKnown.Load() {
		t.Error("the speed of a run that has ended still counts")
	}
}

// Checks of the hardware and pictures of trailers wait for a server that
// converts nothing. A frame nobody asked for must not end them.
func TestAheadEndsNoCheck(t *testing.T) {
	check, finish := vaapiCalibration.waitIdleFor(t.Context(), false)
	defer finish()
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		r.arrive(0)
		r.report(r.source("film", time.Minute), 0)
		time.Sleep(5 * r.slow)
		synctest.Wait()
		if len(r.frames("film")) != 1 {
			t.Error("no frame")
		}
	})
	if check.Err() != nil {
		t.Error("a frame ended a check")
	}
}

// Where no frame of a title can be made, that is asked once, not again and
// again while the title is paused.
func TestAheadLooksOnceWithoutAnyFrame(t *testing.T) {
	looks, asked := 0, func() bool { return false }
	inAheadBubble(t, func(o *ThumbOptions) {
		o.Ahead.Held = func(string) (func(time.Duration) bool, bool) {
			looks++
			return nil, asked()
		}
	}, func(t *testing.T, r *aheadRig) {
		src := r.source("film", time.Minute)
		r.report(src, 0)
		time.Sleep(time.Hour)
		synctest.Wait()
		if looks != 1 {
			t.Errorf("%d looks while paused, want 1", looks)
		}
		r.arrive(0)
		time.Sleep(time.Minute)
		synctest.Wait()
		if looks != 2 {
			t.Errorf("%d looks after more has loaded, want 2", looks)
		}
		// A frame that somebody asks for keeps the start of the file to itself.
		// That says nothing about the title, whether it works or not, and also
		// when it is through before the look is.
		for n, works := range []bool{true, false} {
			r.set(func() { r.decode = nil })
			if !works {
				r.set(func() { r.decode = func(int) (bool, error) { return false, errors.New("cannot be read") } })
			}
			before := looks
			position := time.Duration(n+1) * 10 * time.Second
			asked = func() bool {
				asked = func() bool { return false }
				src := src
				src.Request = &core.TrickplayRequest{Start: position, Slots: 1}
				r.thumbs.RequestTrickplay(context.Background(), src)
				for !r.thumbs.isIdle("film") {
					time.Sleep(time.Second)
				}
				return true
			}
			r.report(src, position)
			time.Sleep(time.Minute)
			synctest.Wait()
			if got := looks - before; got != 2 || (len(r.frames("film")[position]) != 0) != works {
				t.Errorf("the asked frame works %v: %d looks, want 2, %d frames", works, got, len(r.frames("film")))
			}
		}
	})
}

// The cell somebody points at is there after one frame, not after the sheet.
func TestPointedThumbnailComesFirst(t *testing.T) {
	point := func(r *aheadRig, src core.TrickplaySource, at, sheet int) {
		src.Request = &core.TrickplayRequest{Start: time.Duration(at) * time.Second, Slots: 1, Pointed: true}
		r.thumbs.RequestTrickplay(context.Background(), src)
		src.Request = &core.TrickplayRequest{Start: time.Duration(sheet) * time.Second, Slots: 10, Pointed: true}
		r.thumbs.RequestTrickplay(context.Background(), src)
	}
	there := func(r *aheadRig) []time.Duration {
		synctest.Wait()
		return slices.Sorted(maps.Keys(r.frames("film")))
	}
	sheet := seconds(480, 500, 510, 520, 530, 540, 550, 560, 570, 580, 590) // with the minute before
	for _, at := range []int{500, 550, 590} {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			src := r.source("film", time.Hour)
			point(r, src, at, 500)
			time.Sleep(r.slow)
			if got := there(r); !slices.Equal(got, seconds(at)) {
				t.Errorf("%d s: %v after one frame", at, got)
			}
			if state, _ := r.thumbs.TrickplayState("film", time.Hour); state.Revision == 0 || len(state.Slots) == 0 || !state.Generating {
				t.Errorf("%d s: told of %+v", at, state)
			}
			time.Sleep(time.Minute)
			if got := there(r); !slices.Equal(got, sheet) {
				t.Errorf("%d s: %v in the end, want %v", at, got, sheet)
			}
		})
	}
	t.Run("while the processor converts a film", func(t *testing.T) {
		var converting atomic.Bool
		inAheadBubble(t, func(o *ThumbOptions) { o.Converting = converting.Load }, func(t *testing.T, r *aheadRig) {
			src := r.source("film", time.Hour)
			converting.Store(true)
			point(r, src, 550, 500)
			time.Sleep(r.slow)
			if got := there(r); !slices.Equal(got, seconds(550)) {
				t.Errorf("%v after one frame", got)
			}
			time.Sleep(time.Minute)
			point(r, src, 2050, 2000)
			time.Sleep(r.slow + convertingPoll)
			if got := there(r); !slices.Equal(got, seconds(550, 2050)) {
				t.Errorf("%v at the second place", got)
			}
			// Somebody else hovers over the same film: both get theirs.
			point(r, src, 3000, 3000)
			point(r, src, 3050, 3000)
			hover := src
			hover.Viewer, hover.Request = t.Context(), &core.TrickplayRequest{Start: 1000 * time.Second, Slots: 1}
			r.thumbs.RequestTrickplay(context.Background(), hover)
			time.Sleep(4 * r.slow)
			synctest.Wait() // the last of the four is through at this moment
			if got := r.frames("film"); len(got[3050*time.Second]) == 0 || len(got[1000*time.Second]) == 0 {
				t.Errorf("%v with two viewers", there(r))
			}
			converting.Store(false)
			time.Sleep(time.Minute)
			if got := there(r); len(got) < 11 || !slices.Contains(got, 3090*time.Second) {
				t.Errorf("%v after the film", got)
			}
		})
	})
	t.Run("then somewhere else", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			src := r.source("film", time.Hour)
			point(r, src, 590, 500)
			time.Sleep(r.slow * 5 / 2) // the minute mark is there, four more are in work
			point(r, src, 2000, 2000)
			before := there(r)
			time.Sleep(r.slow)
			if got := there(r); !slices.Equal(got, append(before, 2000*time.Second)) {
				t.Errorf("%v one frame after %v", got, before)
			}
			// One that is there already is no reason to stop.
			point(r, src, 2000, 2000)
			time.Sleep(time.Minute)
			if got := there(r); len(got) != len(before)+11 || got[len(got)-1] != 2090*time.Second {
				t.Errorf("%v in the end, %v before", got, before)
			}
		})
	})
	t.Run("many places while the worker is busy", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			src, other := r.source("film", 2*time.Hour), r.source("film", 2*time.Hour)
			other.InputURL += "-2"
			busy := src
			busy.Request = &core.TrickplayRequest{Slots: 1}
			r.slow = time.Minute
			r.thumbs.RequestTrickplay(context.Background(), busy)
			synctest.Wait()
			waiting := func() []core.TrickplaySource {
				r.thumbs.mu.Lock()
				defer r.thumbs.mu.Unlock()
				job := r.thumbs.running["film"]
				if job == nil {
					return nil
				}
				return slices.Clone(job.pending)
			}
			point(r, other, 6500, 6500)
			for n := range 20 {
				point(r, src, 1000+100*n, 1000+100*n)
			}
			pending := waiting()
			if len(pending) != 4 {
				t.Fatalf("%d requests wait, want one frame and one sheet for each play", len(pending))
			}
			for _, play := range []struct {
				input string
				at    time.Duration
			}{{src.InputURL, 2900 * time.Second}, {other.InputURL, 6500 * time.Second}} {
				for _, slots := range []int{1, 10} {
					if !slices.ContainsFunc(pending, func(next core.TrickplaySource) bool {
						return next.InputURL == play.input && next.Request.Start == play.at && next.Request.Slots == slots
					}) {
						t.Errorf("missing %d-slot request for %s at %v", slots, play.input, play.at)
					}
				}
			}
			// The queue has an end, also for places.
			for n := range 40 {
				src := src
				src.Request = &core.TrickplayRequest{Start: time.Duration(n) * 100 * time.Second, Slots: 10}
				r.thumbs.RequestTrickplay(context.Background(), src)
			}
			for n := range 5 {
				src := src
				src.InputURL += strconv.Itoa(n)
				point(r, src, 7000, 7000)
			}
			if all := len(waiting()); all != maxPendingPreviews {
				t.Errorf("%d wait, want %d", all, maxPendingPreviews)
			}
			r.set(func() { r.slow = time.Second })
		})
	})
	t.Run("before a sheet of another app, which is made too", func(t *testing.T) {
		inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
			src := r.source("film", time.Hour)
			for _, start := range []time.Duration{100 * time.Second, 300 * time.Second} {
				src := src
				src.Request = &core.TrickplayRequest{Start: start, Slots: 10}
				r.thumbs.RequestTrickplay(context.Background(), src)
			}
			time.Sleep(r.slow / 2)
			point(r, src, 2000, 2000)
			for len(r.frames("film")[300*time.Second]) == 0 && r.thumbs.frameCount("film") < 40 {
				time.Sleep(r.slow)
				synctest.Wait()
			}
			if len(r.frames("film")[2000*time.Second]) == 0 {
				t.Error("it had to wait for the second sheet")
			}
			time.Sleep(time.Minute)
			if n := len(there(r)); n != 11+10+11 {
				t.Errorf("%d frames in the end", n)
			}
		})
	})
}

// The file of a title changes when it is saved, not with each frame.
func TestAheadLeavesTheFileAlone(t *testing.T) {
	inAheadBubble(t, nil, func(t *testing.T, r *aheadRig) {
		src := r.source("film", time.Minute)
		r.arrive(0)
		r.report(src, 0)
		r.through()
		time.Sleep(aheadSave)
		r.through()
		file := r.thumbs.previewFile("film", false)
		before, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		r.arrive(10)
		r.through()
		after, err := os.Stat(file)
		if err != nil || len(r.frames("film")) != 2 || !after.ModTime().Equal(before.ModTime()) {
			t.Errorf("%d frames, %v, written at %v, before at %v", len(r.frames("film")), err, after.ModTime(), before.ModTime())
		}
	})
}

type stuckAheadRunner struct {
	Runner
	first  chan struct{}
	gone   chan struct{}
	starts atomic.Int32
}

func (r *stuckAheadRunner) Run(ctx context.Context, cmd Command) error {
	if r.starts.Add(1) != 1 {
		return r.Runner.Run(ctx, cmd)
	}
	close(r.first)
	<-ctx.Done()
	return &leftBehind{ctx.Err(), r.gone}
}

func TestAheadLeavesStuckProcessAloneBeforeNextFrame(t *testing.T) {
	var runner *stuckAheadRunner
	var startPlayback context.CancelFunc
	inAheadBubble(t, func(o *ThumbOptions) {
		runner = &stuckAheadRunner{Runner: o.Runner, first: make(chan struct{}), gone: make(chan struct{})}
		o.Runner = runner
		o.Ahead.WatchPlayback = func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			startPlayback = cancel
			return ctx, cancel
		}
	}, func(t *testing.T, r *aheadRig) {
		src := r.source("first", time.Minute)
		keyframesEvery(&src, 10*time.Second)
		r.arrive(0, 10)
		r.report(src, 0)
		<-runner.first

		// Another look becomes eligible as soon as the worker gives way.
		startPlayback()
		r.thumbs.mu.Lock()
		r.thumbs.ahead.wakeLocked()
		r.thumbs.mu.Unlock()
		synctest.Wait()
		if got := runner.starts.Load(); got != 1 {
			t.Errorf("%d processes started before the first exited", got)
		}
		close(runner.gone)
		synctest.Wait()
		if got := runner.starts.Load(); got != 2 {
			t.Errorf("got %d process starts after the first exited, want 2", got)
		}
	})
}
