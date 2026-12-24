package transcode

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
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

// aheadRig is a store with a worker that does not really wait: its rests only
// move the clock on, and with nothing to do it stands still until look.
type aheadRig struct {
	t      *testing.T
	thumbs *Thumbnails
	idle   chan struct{} // the worker found nothing to do
	resume chan struct{}

	mu      sync.Mutex
	now     time.Time
	here    map[time.Duration]bool
	looks   int
	opened  []time.Duration
	rests   []time.Duration
	active  int           // runs ahead of time at this moment
	hold    bool          // the next run waits for its end
	held    chan struct{} // it does so now
	broken  map[time.Duration]bool
	refused bool // no capacity
	slow    time.Duration
}

func newAheadRig(t *testing.T, change func(*ThumbOptions)) *aheadRig {
	t.Helper()
	r := &aheadRig{t: t, now: time.Unix(1000, 0), here: map[time.Duration]bool{}, broken: map[time.Duration]bool{},
		idle: make(chan struct{}), resume: make(chan struct{}), held: make(chan struct{}, 1), slow: time.Second}
	o := ThumbOptions{Runner: r, FFmpeg: "ffmpeg", OnDemand: true, Logger: testLogger(t), CacheDir: t.TempDir()}
	o.Ahead = PreviewAhead{
		Spacing: 10 * time.Second,
		Capacity: func(ctx context.Context) (context.Context, func(), error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.refused {
				return nil, nil, ErrTooManyTranscodes
			}
			return ctx, func() {}, nil
		},
		Held: func(string) func(time.Duration) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.looks++
			return func(at time.Duration) bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.here[at]
			}
		},
		HeldInput: func(_ context.Context, _ string, at time.Duration) (string, func(), error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.opened = append(r.opened, at)
			if r.broken[at] {
				return "", nil, core.ErrNotAvailable
			}
			return "http://127.0.0.1/clip", func() {}, nil
		},
	}
	if change != nil {
		change(&o)
	}
	r.thumbs = r.open(o)
	return r
}

func (r *aheadRig) open(o ThumbOptions) *Thumbnails {
	thumbs := NewThumbnails(o)
	thumbs.ahead.now = func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.now
	}
	thumbs.ahead.rest = func(ctx context.Context, d time.Duration, wake <-chan struct{}) {
		if wake == nil {
			r.mu.Lock()
			r.rests = append(r.rests, d)
			r.now = r.now.Add(d)
			r.mu.Unlock()
			return
		}
		select {
		case r.idle <- struct{}{}:
		case <-ctx.Done():
			return
		}
		select {
		case <-r.resume:
		case <-ctx.Done():
		}
	}
	r.t.Cleanup(func() { _ = thumbs.Close() })
	return thumbs
}

func (*aheadRig) Start(Command) (Process, error) {
	return nil, errors.New("previews only run to their end")
}

func (r *aheadRig) Run(ctx context.Context, cmd Command) error {
	if !cmd.PreviewPriority {
		r.t.Error("a preview ran at an ordinary priority")
	}
	r.mu.Lock()
	if strings.Contains(strings.Join(cmd.Args, " "), "ether-preview-ahead-") {
		if r.active++; r.active > 1 {
			r.t.Error("two frames ahead of time at once")
		}
		defer r.set(func() { r.active-- })
	}
	hold := r.hold
	r.hold = false
	r.now = r.now.Add(r.slow / 2) // two runs make a frame
	r.mu.Unlock()
	if hold {
		r.held <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	out := cmd.Args[len(cmd.Args)-1]
	body := []byte{1}
	if filepath.Ext(out) == ".jpg" {
		body = grayJPEG(r.t, 200)
		if strings.Contains(strings.Join(cmd.Args, " "), "ether-preview-ahead-") {
			body = grayJPEG(r.t, 50)
		}
	}
	return os.WriteFile(out, body, 0600)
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

func (r *aheadRig) source(key string, duration time.Duration) core.TrickplaySource {
	return core.TrickplaySource{ReleaseID: key, InputURL: "http://127.0.0.1/" + key, Info: core.MediaInfo{
		Duration: duration, KeyframesSource: core.KeyframeIndexMKVCues, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}}
}

// report is what playback says every ten seconds. It returns once the worker
// has done what it can.
func (r *aheadRig) report(src core.TrickplaySource, position time.Duration) {
	r.t.Helper()
	src.AvailableUntil = position
	r.thumbs.EnsureTrickplay(context.Background(), src)
	r.waitIdle()
}

func (r *aheadRig) waitIdle() {
	r.t.Helper()
	select {
	case <-r.idle:
	case <-time.After(10 * time.Second):
		r.t.Fatal("the worker does not come to rest")
	}
}

// waitHeld waits for a run that does not end by itself.
func (r *aheadRig) waitHeld() {
	r.t.Helper()
	select {
	case <-r.held:
	case <-time.After(10 * time.Second):
		r.t.Fatal("nothing runs")
	}
}

// look lets a worker at rest look again, and waits for the end of its work.
func (r *aheadRig) look() {
	r.t.Helper()
	r.resume <- struct{}{}
	r.waitIdle()
}

// ends waits for the end of the worker, which may still look once more.
func (r *aheadRig) ends() {
	r.t.Helper()
	waitThumbFor(r.t, "the worker to end", func() bool {
		select {
		case <-r.idle:
		case r.resume <- struct{}{}:
		default:
		}
		r.thumbs.mu.Lock()
		defer r.thumbs.mu.Unlock()
		return !r.thumbs.ahead.working && len(r.thumbs.ahead.titles) == 0 && r.thumbs.ahead.key == ""
	})
}

func (r *aheadRig) take() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	opened := r.opened
	r.opened = nil
	return opened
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

func seconds(at ...int) (out []time.Duration) {
	for _, s := range at {
		out = append(out, time.Duration(s)*time.Second)
	}
	return out
}

func TestAheadMakesWhatIsHere(t *testing.T) {
	r := newAheadRig(t, nil)
	src := r.source("film", 3*time.Minute)
	// A keyframe every 20 s: two marks each show the same one.
	for at := time.Duration(0); at < src.Info.Duration; at += 20 * time.Second {
		src.Info.Keyframes = append(src.Info.Keyframes, core.KeyframePoint{Time: at, Offset: int64(at)})
	}
	r.report(src, 0)
	if got := r.take(); len(got) != 0 || r.thumbs.frameCount("film") != -1 {
		t.Fatalf("made %v of a title that is not here", got)
	}
	r.set(func() {
		for _, at := range seconds(0, 10, 20, 30, 60, 70, 80) {
			r.here[at] = true
		}
	})
	r.look()
	if got, want := r.take(), seconds(0, 60, 20, 80); !slices.Equal(got, want) {
		t.Errorf("made %v, want %v", got, want)
	}
	frames := r.frames("film")
	for _, at := range seconds(0, 10, 20, 30, 60, 70, 80, 90) {
		if len(frames[at]) == 0 {
			t.Errorf("no frame at %s", at)
		}
	}
	if len(frames) != 8 {
		t.Errorf("%d frames", len(frames))
	}
	r.mu.Lock()
	for _, rest := range r.rests {
		if rest < 4*r.slow {
			t.Errorf("rested %s after a frame that took %s", rest, r.slow)
		}
	}
	r.mu.Unlock()
	if state, ok := r.thumbs.TrickplayState("film", src.Info.Duration); !ok || state.Generating {
		t.Errorf("state %+v, %v: apps must not wait for these", state, ok)
	}

	// The next play finds them on disk.
	r.thumbs.CancelTrickplay("film")
	r.ends()
	r.set(func() { r.here[100*time.Second] = true })
	o := ThumbOptions{Runner: r, FFmpeg: "ffmpeg", OnDemand: true, Logger: testLogger(t), CacheDir: r.thumbs.cacheDir, Ahead: r.thumbs.ahead.PreviewAhead}
	r.thumbs = r.open(o)
	r.report(src, 0)
	if got, want := r.take(), seconds(100); !slices.Equal(got, want) {
		t.Errorf("the next play made %v, want %v", got, want)
	}
}

// Whoever has it off pays nothing: no worker, no look at what is here.
func TestAheadOffCostsNothing(t *testing.T) {
	r := newAheadRig(t, func(o *ThumbOptions) { o.Ahead.Spacing = 0 })
	r.set(func() {
		for _, at := range seconds(0, 10, 20, 30, 40, 50, 60) {
			r.here[at] = true
		}
	})
	src := r.source("film", 70*time.Second)
	off := func(what string) {
		t.Helper()
		looks := r.looks
		if r.thumbs.TrickplayAhead() {
			t.Errorf("%s: wants reports", what)
		}
		r.thumbs.EnsureTrickplay(t.Context(), src)
		r.thumbs.mu.Lock()
		working, titles := r.thumbs.ahead.working, len(r.thumbs.ahead.titles)
		r.thumbs.mu.Unlock()
		if working || titles != 0 || r.looks != looks {
			t.Errorf("%s: worker %v, %d titles, %d looks", what, working, titles, r.looks-looks)
		}
	}
	off("off")

	// On during a play, from the next report on.
	r.thumbs.SetPreviewAhead(time.Minute)
	r.report(src, 0)
	if got, want := r.take(), seconds(0, 60); !slices.Equal(got, want) {
		t.Errorf("every minute: %v, want %v", got, want)
	}
	r.thumbs.SetPreviewAhead(30 * time.Second)
	r.look()
	if got, want := r.take(), seconds(30); !slices.Equal(got, want) {
		t.Errorf("every 30 seconds: %v, want %v", got, want)
	}
	r.thumbs.SetPreviewAhead(0)
	r.ends()
	if n := len(r.frames("film")); n != 3 {
		t.Errorf("%d frames after it was switched off, want 3", n)
	}
	off("off again")

	// Without seek previews the setting does nothing.
	r.thumbs.SetPreviewEnabled(false)
	r.thumbs.SetPreviewAhead(10 * time.Second)
	off("seek previews off")
	r.thumbs.SetPreviewEnabled(true)
	r.report(src, 0)
	if got, want := r.take(), seconds(10, 20, 40, 50); !slices.Equal(got, want) {
		t.Errorf("both on: %v, want %v", got, want)
	}
	r.thumbs.SetPreviewEnabled(false)
	r.ends()
	off("seek previews off again")

	// A spacing between the cells of the sheets would make frames nobody finds.
	r.thumbs.SetPreviewEnabled(true)
	r.thumbs.SetPreviewAhead(15 * time.Second)
	off("off the grid")
}

func TestAskedFrameEndsAheadFrame(t *testing.T) {
	r := newAheadRig(t, nil)
	r.set(func() { r.here[0], r.here[10*time.Second], r.hold = true, true, true })
	src := r.source("film", time.Minute)
	for at := time.Duration(0); at < src.Info.Duration; at += 20 * time.Second {
		src.Info.Keyframes = append(src.Info.Keyframes, core.KeyframePoint{Time: at, Offset: int64(at)})
	}
	r.thumbs.EnsureTrickplay(t.Context(), src)
	r.waitHeld()
	other := r.source("other", time.Minute)
	other.Request = &core.TrickplayRequest{Start: 20 * time.Second, Slots: 1}
	r.thumbs.RequestTrickplay(t.Context(), other)
	waitThumbFor(t, "the asked frame", func() bool { return len(r.frames("other")[20*time.Second]) != 0 && r.thumbs.isIdle("other") })
	r.waitIdle()
	// The frame that gave way gets another try, an asked one stays as it is.
	for _, at := range seconds(10, 30) {
		src.Request = &core.TrickplayRequest{Start: at, Slots: 1}
		r.thumbs.RequestTrickplay(t.Context(), src)
		waitThumbFor(t, "the asked frame", func() bool { return len(r.frames("film")[at]) != 0 && r.thumbs.isIdle("film") })
	}
	asked := r.frames("film")
	if len(asked[0]) == 0 {
		t.Fatal("an asked frame comes with the one of its minute")
	}
	r.take()
	r.set(func() { r.here[20*time.Second] = true }) // the keyframe that 30 s shows as well
	r.look()
	if got, want := r.take(), seconds(20); !slices.Equal(got, want) {
		t.Errorf("made %v, want %v", got, want)
	}
	for at, frame := range r.frames("film") {
		if was := asked[at]; was != nil && !bytes.Equal(was, frame) {
			t.Errorf("the asked frame at %s was replaced", at)
		}
	}

	// None starts while an asked one runs or waits.
	r.set(func() { r.here[40*time.Second], r.hold = true, true })
	src.Request = &core.TrickplayRequest{Start: 50 * time.Second, Slots: 1}
	r.thumbs.RequestTrickplay(t.Context(), src)
	r.waitHeld()
	r.look()
	if got := r.take(); len(got) != 0 {
		t.Errorf("made %v beside an asked frame", got)
	}
}

// There is one worker for the whole server, however many play.
func TestAheadOneFrameAtATime(t *testing.T) {
	r := newAheadRig(t, nil)
	r.set(func() { r.here[0], r.hold = true, true })
	a, b := r.source("a", time.Minute), r.source("b", time.Minute)
	r.thumbs.EnsureTrickplay(t.Context(), a)
	r.waitHeld()
	for range 3 {
		r.thumbs.EnsureTrickplay(t.Context(), a)
		r.thumbs.EnsureTrickplay(t.Context(), b)
	}
	time.Sleep(50 * time.Millisecond) // time for a second worker to begin
	if got := r.take(); len(got) != 1 {
		t.Errorf("%d frames in work", len(got))
	}
}

// The title in work is in use, though no asked job runs for it.
func TestAheadTitleStaysInMemory(t *testing.T) {
	r := newAheadRig(t, func(o *ThumbOptions) { o.MaxReleases = 1 })
	_, cancel, ok := r.thumbs.claimAhead("film", time.Minute)
	if !ok {
		t.Fatal("no claim")
	}
	defer cancel()
	other := r.source("other", time.Minute)
	other.Request = &core.TrickplayRequest{Slots: 1}
	r.thumbs.RequestTrickplay(t.Context(), other)
	waitThumbFor(t, "the asked frame", func() bool { return r.thumbs.isIdle("other") })
	if r.thumbs.frameCount("film") < 0 {
		t.Error("another title pushed it out")
	}
}

func TestAheadEndsWithThePlay(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(*aheadRig)
	}{
		{"last viewer left", func(r *aheadRig) { r.thumbs.CancelTrickplay("film") }},
		{"switched off", func(r *aheadRig) { r.thumbs.SetPreviewAhead(0) }},
		{"seek previews off", func(r *aheadRig) { r.thumbs.SetPreviewEnabled(false) }},
		{"server ends", func(r *aheadRig) { _ = r.thumbs.Close() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newAheadRig(t, nil)
			r.set(func() { r.here[0] = true })
			src := r.source("film", time.Minute)
			r.report(src, 0)
			r.set(func() { r.here[10*time.Second], r.hold = true, true })
			r.resume <- struct{}{}
			r.waitHeld() // the frame in work ends only when it is told to
			c.end(r)
			if len(r.thumbs.ahead.wake) == 0 && c.name != "server ends" {
				t.Error("the worker sleeps on")
			}
			r.ends()
			if got := len(r.frames("film")); got != 1 {
				t.Errorf("%d frames, want the one from before", got)
			}
			files, _ := filepath.Glob(filepath.Join(r.thumbs.cacheDir, "*.bif"))
			if len(files) != 1 {
				t.Errorf("%d files: the frames were not saved", len(files))
			}
		})
	}
	t.Run("source gone", func(t *testing.T) {
		r := newAheadRig(t, nil)
		current := true
		src := r.source("film", time.Minute)
		src.Current = func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return current
		}
		r.set(func() { r.here[0] = true })
		r.report(src, 0)
		r.take()
		r.set(func() { current, r.here[10*time.Second] = false, true })
		r.resume <- struct{}{}
		// It finds the source gone, then has nothing to do and settles.
		r.waitIdle()
		r.ends()
		if got := r.take(); len(got) != 0 {
			t.Errorf("made %v from a source that is gone", got)
		}
	})
}

// A frame that cannot be made costs one try in a play and says nothing about
// the title.
func TestAheadTriesEachFrameOnce(t *testing.T) {
	r := newAheadRig(t, nil)
	r.set(func() { r.here[0], r.here[10*time.Second], r.broken[0] = true, true, true })
	src := r.source("film", time.Minute)
	r.report(src, 0)
	r.look()
	if got, want := r.take(), seconds(0, 10); !slices.Equal(got, want) {
		t.Errorf("tried %v, want %v", got, want)
	}
	if r.thumbs.TrickplayFailed("film", &core.TrickplayRequest{Slots: 1}) || !r.thumbs.TrickplayAvailable("film") {
		t.Error("the title counts as failed")
	}
	// Without leave to work there is no try at all.
	r.set(func() { r.here[20*time.Second], r.refused = true, true })
	r.look()
	if got := r.take(); len(got) != 0 {
		t.Errorf("made %v without leave", got)
	}
	r.set(func() { r.refused = false })
	r.look()
	if got, want := r.take(), seconds(20); !slices.Equal(got, want) {
		t.Errorf("made %v, want %v", got, want)
	}
	// Another play tries again.
	r.thumbs.CancelTrickplay("film")
	r.ends()
	r.set(func() { r.broken = nil })
	r.report(src, 0)
	if got, want := r.take(), seconds(0); !slices.Equal(got, want) {
		t.Errorf("the next play made %v, want %v", got, want)
	}
}

func TestAheadViewersTakeTurns(t *testing.T) {
	r := newAheadRig(t, func(o *ThumbOptions) { o.MaxReleases = 1 }) // each pushes the other out of memory
	inputs := map[string]int{}
	var order []string
	open := r.thumbs.ahead.HeldInput
	r.thumbs.ahead.HeldInput = func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
		inputs[input]++
		order = append(order, strings.TrimPrefix(input, "http://127.0.0.1/"))
		return open(ctx, input, at)
	}
	r.set(func() { r.refused = true })
	a, b := r.source("a", time.Minute), r.source("b", time.Minute)
	r.report(a, 0)
	r.thumbs.EnsureTrickplay(t.Context(), b)
	r.set(func() {
		r.refused = false
		for _, at := range seconds(0, 10, 20) {
			r.here[at] = true
		}
	})
	r.look()
	r.thumbs.mu.Lock()
	defer r.thumbs.mu.Unlock()
	if len(order) != 6 || order[0] == order[1] || order[2] == order[3] || order[4] == order[5] {
		t.Errorf("order %v", order)
	}
}

// Every new revision makes apps load their sheets again, and every save
// writes all frames of the title.
func TestAheadAnnouncesAndSavesRarely(t *testing.T) {
	r := newAheadRig(t, nil)
	r.slow = 5 * time.Second // with its rest a frame takes 25 seconds
	src := r.source("film", 20*time.Minute-10*time.Second)
	saves, revisions, last := 0, 0, uint64(0)
	var file os.FileInfo
	began := r.now
	r.set(func() {
		for at := time.Duration(0); at < src.Info.Duration; at += 10 * time.Second {
			r.here[at] = true
		}
	})
	rest := r.thumbs.ahead.rest
	r.thumbs.ahead.rest = func(ctx context.Context, d time.Duration, wake <-chan struct{}) {
		if state, ok := r.thumbs.TrickplayState("film", src.Info.Duration); ok && state.Revision != last {
			revisions, last = revisions+1, state.Revision
		}
		if files, _ := filepath.Glob(filepath.Join(r.thumbs.cacheDir, "*.bif")); len(files) == 1 {
			if info, err := os.Stat(files[0]); err == nil && !os.SameFile(info, file) {
				saves, file = saves+1, info
			}
		}
		rest(ctx, d, wake)
	}
	r.report(src, 0)
	took := r.now.Sub(began)
	frames := len(r.take())
	if frames != 119 {
		t.Fatalf("%d frames", frames)
	}
	if limit := int(took/time.Minute) + 1; revisions > limit || revisions < limit/3 {
		t.Errorf("%d revisions in %s", revisions, took)
	}
	if limit := int(took / (5 * time.Minute)); saves > limit || saves < limit/2 {
		t.Errorf("%d saves in %s", saves, took)
	}
	// The last frames are told of and saved when the play ends.
	r.thumbs.CancelTrickplay("film")
	r.ends()
	if state, _ := r.thumbs.TrickplayState("film", src.Info.Duration); state.Revision == last {
		t.Error("the last frames were not told of")
	}
	data, _ := filepath.Glob(filepath.Join(r.thumbs.cacheDir, "*.bif"))
	if bif, err := r.thumbs.readPreview(data[0]); err != nil || bif.Len() != 119 {
		t.Errorf("saved %v, %v", bif, err)
	}
}
