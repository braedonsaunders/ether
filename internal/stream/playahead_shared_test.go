package stream

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func planOf(s *source) (c *cursor, from, to int64, ok bool) {
	r, ok := s.playPlan()
	return r.c, r.from, r.to, ok
}

// Several sessions play one source. Whoever has the least ready is filled
// first, up to ordinary depth, and only then is the lead of one of them extended.
func TestWhoIsFilledWhileSeveralPlay(t *testing.T) {
	const (
		short = 0
		full  = 1 << 40 // capped to the ordinary depth below
		room  = 64 << 20
	)
	type reader struct {
		viewer string // "" for a read of no session
		at     int64  // MiB
		kept   int64  // bytes past the reader
		ago    time.Duration
		probe  bool
	}
	type want struct {
		reader int
		past   int64 // where the range ends, from the ordinary depth
	}
	ordinary, extension := int64(playBatch), int64(playSharedExtension)
	for _, tc := range []struct {
		name    string
		readers []reader
		want    want
	}{
		{"one viewer", []reader{{viewer: "a", kept: full}}, want{0, room}},
		{"one viewer still filling mixes both", []reader{{viewer: "a", kept: short}}, want{0, room}},
		{"one viewer after a seek", []reader{{viewer: "a", kept: full}, {viewer: "a", at: 9000, kept: short, ago: time.Second}}, want{0, room}},
		{"one viewer and a read of no session", []reader{{viewer: "a", kept: full}, {at: 9000, kept: short, ago: time.Second}}, want{0, room}},
		{"one viewer whose reader such a read moved", []reader{{kept: full}, {viewer: "a", at: 9000, kept: short, ago: time.Second}}, want{0, room}},
		{"both short, this one has less ready", []reader{{viewer: "a", kept: 20 << 20}, {viewer: "b", at: 9000, kept: 30 << 20, ago: time.Second}}, want{0, 0}},
		{"both short, the other one has less ready", []reader{{viewer: "a", kept: 30 << 20}, {viewer: "b", at: 9000, kept: 20 << 20, ago: time.Second}}, want{1, 0}},
		{"both short alike, the latest first", []reader{{viewer: "a", kept: short}, {viewer: "b", at: 9000, kept: short, ago: time.Second}}, want{0, 0}},
		{"the other one is short", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: short, ago: time.Second}}, want{1, 0}},
		{"the other one is short, close behind", []reader{{viewer: "a", at: 9000, kept: full}, {viewer: "b", at: 8900, kept: short, ago: time.Second}}, want{1, 0}},
		{"only this one is short", []reader{{viewer: "a", kept: short}, {viewer: "b", at: 9000, kept: full, ago: time.Second}}, want{0, 0}},
		{"both have their depth", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: full, ago: time.Second}}, want{0, extension}},
		{"the other one is within low water", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: 300<<20 - playLowWater + 1, ago: time.Second}}, want{0, extension}},
		{"the other one is just past low water", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: 300<<20 - playLowWater, ago: time.Second}}, want{1, 0}},
		{"the other one is near the end, short", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 32<<10 - 10, kept: short, ago: time.Second}}, want{1, 0}},
		{"the other one is near the end, covered", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 32<<10 - 10, kept: 10 << 20, ago: time.Second}}, want{0, extension}},
		{"the other one seeked and is covered again", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: full, ago: time.Second}, {viewer: "b", at: 4000, kept: short, ago: 30 * time.Second}}, want{0, extension}},
		{"the other one seeked and is short", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: short, ago: time.Second}, {viewer: "b", at: 4000, kept: full, ago: 30 * time.Second}}, want{1, 0}},
		{"the other one stopped reading while short", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: short, ago: playGone - time.Second}}, want{1, 0}},
		{"the other one stopped reading and was filled", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: full, ago: playGone - time.Second}}, want{0, extension}},
		{"the other one is gone, or its viewer changed the device", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: short, ago: playGone}}, want{0, room}},
		{"this one is just within low water: its depth first", []reader{{viewer: "a", kept: 300<<20 - 4<<20}, {viewer: "b", at: 9000, kept: full, ago: time.Second}}, want{0, 0}},
		{"a read of no session came last, both have their depth", []reader{{at: 5000, kept: short}, {viewer: "a", kept: full, ago: time.Second}, {viewer: "b", at: 9000, kept: full, ago: 2 * time.Second}}, want{1, extension}},
		{"a read of no session came last, one is short", []reader{{at: 5000, kept: short}, {viewer: "a", kept: full, ago: time.Second}, {viewer: "b", at: 9000, kept: 10 << 20, ago: 2 * time.Second}}, want{2, 0}},
		{"both have their depth, the latest was here last", []reader{{viewer: "b", at: 9000, kept: full, ago: time.Second}, {viewer: "a", kept: full}}, want{1, extension}},
		{"the other one only probes", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: short, ago: time.Second, probe: true}}, want{0, room}},
		{"three viewers, two short", []reader{{viewer: "a", kept: full}, {viewer: "b", at: 9000, kept: 10 << 20, ago: time.Second}, {viewer: "c", at: 4000, kept: short, ago: 2 * time.Second}}, want{2, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cache := &roomCache{}
				cache.room.Store(room)
				s, _ := coveredSource(playEngine(t, newFakeFetcher(), cache))
				depth := s.playAheadBytes()
				if depth != 300<<20 {
					t.Fatalf("ordinary depth %d", depth)
				}
				s.cursors = nil
				for _, r := range tc.readers {
					c := &cursor{next: r.at << 20, consumed: playMinConsumed, used: time.Now().Add(-r.ago)}
					if r.probe {
						c.consumed = 1 << 20
					}
					c.playNext = c.next + min(r.kept, depth)
					c.tally.Store(s.sessions.of(r.viewer))
					s.cursors = append(s.cursors, c)
				}
				c, from, to, ok := planOf(s)
				if !ok || c != s.cursors[tc.want.reader] {
					t.Fatalf("planned %v for another reader", ok)
				}
				end := c.next + min(depth, s.plan.size-c.next) + tc.want.past
				if tc.want.past == 0 {
					end = min(end, from+ordinary)
				}
				if from != max(c.playNext, c.next) || to != end {
					t.Fatalf("range from %d to %d MiB past the reader, want the end at %d", (from-c.next)>>20, (to-c.next)>>20, (end-c.next)>>20)
				}
			})
		})
	}
}

// sharedRun is a source whose loop does not run, with one reader, of session
// a at 2 MiB, on an engine that never finishes a read-ahead article until
// release. Tests start one batch or one rolling run.
type sharedRun struct {
	*stallFetcher
	src   *source
	a     *cursor
	run   func(*source) (bool, error)
	again bool
	done  chan struct{}
}

func forBothModes(t *testing.T, name string, test func(*testing.T, *sharedRun)) {
	t.Helper()
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(name+"/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
				cache := &roomCache{}
				cache.room.Store(64 << 20)
				r := &sharedRun{stallFetcher: f, run: (*source).playAheadBatch, done: make(chan struct{})}
				engine := playEngine
				if mode == "rolling" {
					engine, r.run = rollingEngine, (*source).playAheadRun
				}
				r.src = goalSource(t, f.fakeFetcher, engine(t, f, cache), "range.mkv")
				synctest.Wait() // the read above may still look at its reader, which the tests change
				r.a = goalCursor(t, r.src)
				r.a.consumed = playMinConsumed
				r.a.tally.Store(r.src.sessions.of("a"))
				test(t, r)
			})
		})
	}
}

// reader adds one of the session, with so much kept past it.
func (r *sharedRun) reader(session string, at, kept int64, ago time.Duration) *cursor {
	c := &cursor{next: at, playNext: at + kept, used: time.Now().Add(-ago), consumed: playMinConsumed}
	c.tally.Store(r.src.sessions.of(session))
	r.src.mu.Lock()
	defer r.src.mu.Unlock()
	r.src.cursors = append(r.src.cursors, c)
	return c
}

func (r *sharedRun) start(t *testing.T) {
	t.Helper()
	go func() { defer close(r.done); r.again, _ = r.run(r.src) }()
	synctest.Wait()
	if r.stalled.Load() == 0 {
		t.Fatal("nothing in flight")
	}
}

// stopped reports whether the range ended by now, and lets it finish.
func (r *sharedRun) stopped() bool {
	time.Sleep(playReplan)
	synctest.Wait()
	stopped := r.canceled.Load() > 0
	close(r.release)
	<-r.done
	return stopped
}

// While two sessions play, a range ends only with the viewer it is for.
func TestSharedRangeEndsOnlyWithItsViewer(t *testing.T) {
	const far = playSize - 2*goalDepth
	for _, kind := range []string{"ordinary depth", "extension"} {
		for _, tc := range []struct {
			name    string
			change  func(r *sharedRun, b *cursor)
			stopped bool
		}{
			{"the other viewer reads", func(r *sharedRun, b *cursor) { b.used = time.Now() }, false},
			{"the other viewer leaves", func(r *sharedRun, b *cursor) { b.used = time.Now().Add(-playGone); r.a.used = time.Now() }, false},
			{"its viewer seeks", func(r *sharedRun, _ *cursor) {
				c := &cursor{next: far - goalDepth, used: time.Now(), consumed: playMinConsumed}
				c.tally.Store(r.src.sessions.of("a"))
				r.src.cursors = append(r.src.cursors, c)
			}, true},
			{"its viewer is gone", func(r *sharedRun, b *cursor) { b.used = time.Now(); r.a.used = b.used.Add(-playGone) }, true},
			{"its reader is evicted", func(r *sharedRun, b *cursor) { r.src.cursors = []*cursor{b} }, true},
			{"all readers are dropped", func(r *sharedRun, _ *cursor) { r.src.cursors = nil }, true},
			{"a read of no session takes its position, two others play", func(r *sharedRun, _ *cursor) {
				r.a.tally.Store(nil)
				c := &cursor{next: far - goalDepth, used: time.Now(), consumed: playMinConsumed}
				c.tally.Store(r.src.sessions.of("c"))
				r.src.cursors = append(r.src.cursors, c)
			}, true},
			{"a read of no session takes its position, one other plays", func(r *sharedRun, _ *cursor) { r.a.tally.Store(nil); r.a.used = time.Now() }, false},
			{"another session reads on at its position", func(r *sharedRun, _ *cursor) { r.a.tally.Store(r.src.sessions.of("c")) }, false},
		} {
			forBothModes(t, kind+"/"+tc.name, func(t *testing.T, r *sharedRun) {
				b := r.reader("b", far, goalDepth, time.Second)
				if kind == "extension" {
					r.a.playNext = r.a.next + goalDepth
					r.src.playLead.Store(&readAheadLead{r.a.next, 4 * goalDepth})
				}
				r.start(t)
				time.Sleep(playReplan / 2)
				r.src.mu.Lock()
				tc.change(r, b)
				r.src.mu.Unlock()
				if got := r.stopped(); got != tc.stopped {
					t.Fatalf("stopped %v, want %v", got, tc.stopped)
				}
			})
		}
	}
}

// The latest reader of session a is not the latest that qualifies among all
// readers. Whoever is planned for is then read ahead of, without waiting.
func TestSharedPlanIsCarriedOut(t *testing.T) {
	forBothModes(t, "three readers", func(t *testing.T, r *sharedRun) {
		const position = 8 << 20
		r.src.playLead.Store(&readAheadLead{position, goalDepth})
		r.a.used = time.Now().Add(-2 * time.Second)
		minimum := r.src.playMinBytes()
		b := r.reader("b", position+minimum/8, goalDepth, 3*time.Second)
		a := r.reader("a", position+minimum*3/4, 2<<20, 0) // more than the older one
		a.consumed = 0
		r.start(t)
		if r.stopped() {
			t.Fatal("the plan was dropped again")
		}
		if a.playNext <= a.next+2<<20 || r.a.playNext != 0 || b.playNext != b.next+goalDepth {
			t.Error("another reader was filled")
		}
	})
}

// A reader overtakes a rolling range while its first chunks are on their way.
// The next chunk starts where the reader's own window ends, not behind it.
func TestSharedRollingRangeStartsPastTheNearWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mib = 1 << 20
		f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
		doc := post(t, f.fakeFetcher, mib, postFile{name: "overtaken.mkv", data: mkvBytes(48, 160*mib)})
		cache := &roomCache{}
		cache.room.Store(1 << 30)
		e := newTestEngine(t, f, cache, Options{
			HotBufferBytes: 8 * mib, ReadAheadMin: mib, ReadAheadMax: mib, PlaybackReadAhead: 40 * time.Minute,
			PrefetchParallel: defaultPrefetchParallel + 1,
		})
		src := openSource(t, e, "overtaken", doc).(*source)
		src.playRate.Store(40 * mib / int64((40 * time.Minute).Seconds()))
		at := func(session string, next, kept int64) *cursor {
			c := &cursor{next: next, playNext: next + kept, used: time.Now(), consumed: playMinConsumed}
			c.tally.Store(src.sessions.of(session))
			src.cursors = append(src.cursors, c)
			return c
		}
		a := at("a", 10*mib, 0)
		a.window = 2 * mib // the near read-ahead's
		at("b", 100*mib, 40*mib)
		done := make(chan struct{})
		go func() { defer close(done); _, _ = src.playAheadRun() }()
		synctest.Wait()
		inFlight := f.stalled.Load() // the first article of each chunk
		if inFlight == 0 || inFlight > 5 {
			t.Fatalf("%d chunks in flight", inFlight)
		}
		src.mu.Lock()
		a.next += 30 * mib
		src.mu.Unlock()
		close(f.release)
		<-done
		for i := 12 + int(inFlight)*playChunk/mib; i < 49; i++ {
			want := 0
			if i >= 42 {
				want = 1
			}
			if n := f.laneCalls(postID("overtaken.mkv", i+1), core.PriorityPrefetch); n != want {
				t.Errorf("article %d asked for %d times, want %d", i, n, want)
			}
		}
	})
}

// A range planned for a lone viewer can take minutes. It ends once another
// viewer has joined and somebody is short, also when that viewer reads so
// seldom that the first one is always the latest reader. The ordinary depth of
// the first one goes on while that has the least ready.
func TestJoiningEndsTheRangeOfALoneViewer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		lead        bool
		kept, other int64 // what the first viewer and the one who joins have
		ends        bool
	}{
		{"the other one is short", true, goalDepth, 0, true},
		{"both are short, the first one more, past its depth", true, 0, 1 << 20, true},
		{"both are short, the first one more", false, 0, 2 << 20, false},
		{"both are short, the other one more", false, 2 << 20, 0, true},
		{"only the first one is short", false, 0, goalDepth, false},
		{"nobody is short", true, goalDepth, goalDepth, false},
	} {
		forBothModes(t, tc.name, func(t *testing.T, r *sharedRun) {
			r.a.playNext = r.a.next + tc.kept
			if tc.lead {
				r.src.playLead.Store(&readAheadLead{r.a.next, 4 * goalDepth})
			}
			r.start(t)
			r.reader("b", playSize-2*goalDepth, tc.other, time.Second)
			if got := r.stopped(); got != tc.ends {
				t.Errorf("ended %v, want %v", got, tc.ends)
			}
			if tc.ends && !r.again {
				t.Error("no new plan after the range")
			}
		})
	}
}

// A small cache: all viewers of one source together get no more ordinary depth
// than one alone, each an equal part.
func TestSharedDepthStaysWithinTheShareOfTheSource(t *testing.T) {
	for viewers := 1; viewers <= maxCursors; viewers++ {
		synctest.Test(t, func(t *testing.T) {
			const limit = 800 << 20
			s, _ := coveredSource(playEngine(t, newFakeFetcher(), &cappedPlayCache{limit: limit}))
			s.playLead.Store(nil)
			s.cursors = nil
			for i := range viewers {
				c := &cursor{next: int64(i) * 4 << 30, consumed: playMinConsumed, used: time.Now()}
				c.tally.Store(s.sessions.of(fmt.Sprint(i)))
				s.cursors = append(s.cursors, c)
			}
			for range 100 {
				c, _, to, ok := planOf(s)
				if !ok {
					break
				}
				c.playNext = to
			}
			const share = limit / playCacheShare
			for i, c := range s.cursors {
				if got, want := c.playNext-c.next, int64(share/viewers); got > want || got < want-playLowWater {
					t.Errorf("viewer %d of %d has %d MiB, want %d", i+1, viewers, got>>20, want>>20)
				}
			}
		})
	}
}

// While film A has two viewers, the lone viewer of film B gets the extension
// that he gets beside one viewer, also when the cache is too small for the
// full depth of both. What the two hold of theirs counts as film A's.
func TestSharedSourceLeavesOthersTheirExtension(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name    string
		viewers int
		lead    bool    // film A's
		held    []int64 // MiB past the ordinary depth of A's viewers
		b, a    int64   // MiB of extension each may hold in all
	}{
		{"one viewer without a lead", 1, false, []int64{0}, 64, 0},
		{"two viewers without a lead", 2, false, []int64{0, 0}, 64, 0},
		{"one viewer with a lead", 1, true, []int64{12}, 38, 38},
		{"two viewers with a lead", 2, true, []int64{8, 4}, 38, 34},
		{"two viewers, the quiet one holds its share", 2, true, []int64{0, 80}, 64, 0},
		{"two viewers, the quiet one is short", 2, false, []int64{0, -20}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cache := &cappedPlayCache{limit: 800 * mib}
				cache.room.Store(64 * mib)
				e := playEngine(t, newFakeFetcher(), cache)
				b, bc := coveredSource(e)
				a, _ := coveredSource(e)
				if !tc.lead {
					a.playLead.Store(nil)
				}
				a.cursors = nil
				for i := range tc.viewers {
					c := &cursor{next: int64(i) * 4 << 30, consumed: playMinConsumed, used: time.Now().Add(-time.Duration(i) * time.Second)}
					c.tally.Store(a.sessions.of(fmt.Sprint(i)))
					a.cursors = append(a.cursors, c)
				}
				lead := a.playLead.Swap(nil)
				for range 100 { // the ordinary depth, till its own loop has nothing to do
					c, _, to, ok := planOf(a)
					if !ok {
						break
					}
					c.playNext = to
				}
				a.playLead.Store(lead)
				for i, held := range tc.held {
					a.cursors[i].playNext += held * mib
				}
				bc.playNext = bc.next + b.playAheadBytes()
				_, _, to, yielding := b.playTarget()
				if got := (to - bc.playNext) / mib; got != tc.b || yielding != (tc.b == 0) {
					t.Errorf("%d MiB of extension for the other film, yielding %v; want %d", got, yielding, tc.b)
				}
				if !tc.lead {
					return
				}
				w := a.playWindow()
				if viewers := a.playViewers(); viewers != nil {
					w = viewers[0]
				}
				if to, _ := a.playExtend(w); (to-w.ordinary)/mib != tc.a {
					t.Errorf("%d MiB of extension for its own viewer, want %d", (to-w.ordinary)/mib, tc.a)
				}
			})
		})
	}
}

// Resuming goes on with those who played when the pause began. It does not
// bring back a session that had left before.
func TestResumeBringsNoViewerBack(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ago, quit time.Duration // the last reads before the pause, of the first viewer and the other
		viewers   int
	}{
		{"both played", 0, 20 * time.Second, 2},
		{"the other one had left", 0, playGone, 1},
		{"the other one had left, this one reads seldom", playIdle + time.Minute, 10 * time.Minute, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cache := &roomCache{}
				s, a := coveredSource(playEngine(t, newFakeFetcher(), cache))
				s.ctx, s.playRunning, s.playWake = t.Context(), true, make(chan struct{}, 1)
				time.Sleep(time.Hour)
				b := &cursor{next: 9000 << 20, consumed: playMinConsumed, used: time.Now().Add(-tc.quit)}
				a.used = time.Now().Add(-tc.ago)
				a.tally.Store(s.sessions.of("a"))
				b.tally.Store(s.sessions.of("b"))
				s.cursors = []*cursor{b, a}
				for range 2 {
					s.SetPlaybackPaused(true)
					time.Sleep(5 * time.Minute)
					s.SetPlaybackPaused(true) // reported again
					time.Sleep(5 * time.Minute)
					s.SetPlaybackPaused(false)
					if n := max(1, len(s.playViewers())); n != tc.viewers || s.playWindow().c == nil || n == 1 && s.playWindow().c != a {
						t.Errorf("%d viewers", n)
					}
				}
			})
		})
	}
}

// linkFetcher sends articles over one link of a fixed speed, and nothing
// while it hangs. It keeps which articles of the film arrived.
type linkFetcher struct {
	*fakeFetcher
	speed      float64 // bytes per second
	hang, back time.Time

	// refuse says which articles the read-ahead cannot have, as when only a
	// block account still holds them.
	refuse func(id string) bool

	mu    sync.Mutex
	free  time.Time
	got   map[string]bool
	asked map[string]int
}

func (l *linkFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	l.mu.Lock()
	l.asked[id]++
	l.mu.Unlock()
	if prio == core.PriorityPrefetch && l.refuse != nil && l.refuse(id) {
		return nil, core.ArticlePart{}, core.ErrUnmeteredArticleUnavailable
	}
	b, part, err := l.fakeFetcher.BodyPart(ctx, id, groups, prio)
	if err != nil {
		return b, part, err
	}
	l.mu.Lock()
	if now := time.Now(); l.free.Before(now) {
		l.free = now
	}
	l.free = l.free.Add(time.Duration(float64(len(b)) / l.speed * float64(time.Second)))
	if l.free.After(l.hang) && l.free.Before(l.back) {
		l.free = l.back
	}
	until := l.free
	l.mu.Unlock()
	// All requests under way share the link: each receives a little of its
	// article all the time, and none does while the link hangs.
	for progress, rest := core.SourceProgressFrom(ctx), len(b); ; {
		left := time.Until(until)
		if left <= 0 {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.got[id] = true
			return b, part, nil
		}
		step := min(left, 100*time.Millisecond)
		select {
		case <-time.After(step):
		case <-ctx.Done():
			return nil, core.ArticlePart{}, ctx.Err()
		}
		if now := time.Now(); progress != nil && progress.Received != nil && (now.Before(l.hang) || now.After(l.back)) {
			n := int(int64(rest) * int64(step) / int64(left))
			rest -= n
			progress.Received(n)
		}
	}
}

const (
	sharedRate   = 256 << 10 // of the film, bytes per second
	sharedDepth  = time.Minute
	sharedLead   = 3 * time.Minute
	sharedBuffer = 10 * time.Second // the player's own
	sharedTick   = 500 * time.Millisecond
	sharedFilm   = 12 * time.Minute
	sharedName   = "film.mkv"
	filmPart     = 64 << 10
)

// sharedViewer reads the film every so often, as much as it played since.
type sharedViewer struct {
	at    time.Duration // of the film
	every time.Duration
	start time.Duration // it joins
	// It reads nothing from stop until resume (0: never again).
	stop, resume time.Duration
}

type sharedPlay struct {
	viewers    []sharedViewer
	speed      float64 // of the link, times the film's rate
	parallel   int     // above the default: rolling
	length     time.Duration
	hang, back time.Duration
	refuse     func(id string) bool
	near       int64 // the most a near window holds, if not 1 MiB
}

// sharedSample is what each viewer has ready past its reader.
type sharedSample struct {
	at    time.Duration
	ready []time.Duration
}

type sharedResult struct {
	samples []sharedSample
	idle    time.Duration   // the longest the link had nothing to do while a viewer was short
	dry     []time.Duration // how long each picture stood still
	most    int             // requests for one article
	twice   int             // requests for an article asked for before
	total   int             // all requests
}

// ready is what the viewer had ready past its reader at the time.
func (r sharedResult) ready(viewer int, at time.Duration) time.Duration {
	for _, s := range r.samples {
		if s.at >= at {
			return s.ready[viewer]
		}
	}
	return -1
}

// play runs the viewers against one source.
func (p sharedPlay) play(t *testing.T) (r sharedResult) {
	synctest.Test(t, func(t *testing.T) {
		f := &linkFetcher{fakeFetcher: newFakeFetcher(), speed: 1 << 40, got: map[string]bool{}, asked: map[string]int{}, refuse: p.refuse}
		cache := &roomCache{}
		cache.room.Store(1 << 30)
		e := newTestEngine(t, f, cache, Options{
			HotBufferBytes: 8 * max(p.near, 1<<20), ReadAheadMin: 1 << 20, ReadAheadMax: max(p.near, 1<<20), PlaybackReadAhead: sharedDepth,
			PrefetchParallel: p.parallel,
		})
		doc := post(t, f.fakeFetcher, filmPart, postFile{name: sharedName, data: mkvBytes(7, int(sharedFilm.Seconds())*sharedRate)})
		src := openSource(t, e, "film", doc).(*source)
		src.SetPlaybackDuration(sharedFilm)
		start := time.Now()
		f.mu.Lock()
		f.speed, f.free = p.speed*sharedRate, start
		if p.hang > 0 {
			f.hang, f.back = start.Add(p.hang), start.Add(p.back)
		}
		f.mu.Unlock()
		r.dry = make([]time.Duration, len(p.viewers))
		pos := make([]int64, len(p.viewers))
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i, v := range p.viewers {
			base := int64(v.at.Seconds()) * sharedRate
			pos[i] = base
			wg.Go(func() {
				ctx := playbackContext(t, fmt.Sprintf("viewer-%d", i))
				time.Sleep(v.start + time.Duration(i)*sharedTick/10)
				due := time.Now().Add(sharedBuffer) // when the next bytes are played
				buf := make([]byte, int64(v.every.Seconds()*sharedRate))
				reported := time.Time{}
				for time.Since(start) < p.length {
					if now := time.Since(start); v.stop > 0 && now >= v.stop && (v.resume == 0 || now < v.resume) {
						if v.resume == 0 {
							return
						}
						due = due.Add(v.resume - now)
						time.Sleep(v.resume - now)
					}
					mu.Lock()
					off := pos[i]
					mu.Unlock()
					if time.Since(reported) >= 10*time.Second {
						src.SetReadAheadLead(max(base, off-int64(sharedBuffer.Seconds())*sharedRate), int64(sharedLead.Seconds())*sharedRate)
						reported = time.Now()
					}
					if _, err := src.ReadAtContext(ctx, buf, off); err != nil {
						t.Error(err)
						return
					}
					if late := time.Since(due); late > 0 {
						r.dry[i] += late
						due = time.Now()
					}
					due = due.Add(v.every)
					mu.Lock()
					pos[i] = off + int64(len(buf))
					mu.Unlock()
					time.Sleep(time.Until(due.Add(-sharedBuffer)))
				}
			})
		}
		var idle time.Duration
		const step = 250 * time.Millisecond
		for time.Since(start) < p.length {
			time.Sleep(step)
			synctest.Wait()
			s := sharedSample{at: time.Since(start)}
			f.mu.Lock()
			mu.Lock()
			for _, off := range pos {
				end := off
				for end < int64(sharedFilm.Seconds())*sharedRate && f.got[postID(sharedName, int(end/filmPart)+1)] {
					end = (end/filmPart + 1) * filmPart
				}
				s.ready = append(s.ready, time.Duration(float64(end-off)/sharedRate*float64(time.Second)))
			}
			mu.Unlock()
			busy := f.free.After(time.Now())
			f.mu.Unlock()
			r.samples = append(r.samples, s)
			if busy || slices.Min(s.ready) >= sharedDepth*3/4 {
				idle = 0
			} else {
				idle += step
			}
			r.idle = max(r.idle, idle)
		}
		wg.Wait()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, n := range f.asked {
			r.most, r.twice, r.total = max(r.most, n), r.twice+n-1, r.total+n
		}
	})
	return r
}

func (r sharedResult) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "idle while short %v, stood still %v, asked again %d, most for one article %d; ready", r.idle, r.dry, r.twice, r.most)
	for at := 30 * time.Second; at <= r.samples[len(r.samples)-1].at; at += 30 * time.Second {
		fmt.Fprintf(&b, " | %.0f:", at.Seconds())
		for i := range r.dry {
			fmt.Fprintf(&b, " %.0f", r.ready(i, at).Seconds())
		}
	}
	return b.String()
}

// Two viewers far apart in one film whose players ask for different amounts at
// a time. Neither may be passed over because the other one reads more often.
func TestBothViewersOfOneFilmAreFilled(t *testing.T) {
	const often = 500 * time.Millisecond
	for _, paces := range [][2]time.Duration{
		{often, often},
		{often, 5 * time.Second},
		{10 * time.Second, often},
	} {
		for _, link := range []struct {
			speed float64
			fast  bool // enough for both films and more
		}{{4, true}, {3, false}} {
			for mode, parallel := range map[string]int{"batch": defaultPrefetchParallel, "rolling": defaultPrefetchParallel + 1} {
				t.Run(fmt.Sprintf("%v and %v/link %v/%s", paces[0], paces[1], link.speed, mode), func(t *testing.T) {
					p := sharedPlay{
						viewers: []sharedViewer{{every: paces[0]}, {at: sharedFilm / 2, every: paces[1]}},
						speed:   link.speed, parallel: parallel, length: 200 * time.Second,
					}
					if link.fast {
						// Shorter than the ordinary depth lasts.
						p.hang, p.back = 130*time.Second, 170*time.Second
					}
					r := p.play(t)
					if r.idle > time.Second {
						t.Errorf("the link had nothing to do for %v while a viewer was short", r.idle)
					}
					if r.most > 3 {
						t.Errorf("one article asked for %d times", r.most)
					}
					if !link.fast {
						if a, b := r.ready(0, 190*time.Second), r.ready(1, 190*time.Second); min(a, b) < 20*time.Second {
							// As below; the range takes 21 s here.
							t.Errorf("ready after 190 s: %v and %v\n%v", a, b, r)
						}
						return
					}
					if a, b := r.ready(0, 80*time.Second), r.ready(1, 80*time.Second); min(a, b) < 25*time.Second {
						// The depth, less the low-water mark, one read of 10 s
						// and the 16 s one range of the extension takes.
						t.Errorf("ready after 80 s: %v and %v", a, b)
					}
					if a, b := r.ready(0, 125*time.Second), r.ready(1, 125*time.Second); max(a, b) < sharedDepth+15*time.Second {
						t.Errorf("no extension after 125 s: %v and %v ready", a, b)
					}
					if r.dry[0]+r.dry[1] > 0 {
						t.Errorf("the pictures stood still for %v", r.dry)
					}
					if t.Failed() {
						t.Log(r)
					}
				})
			}
		}
	}
}

// A line with little to spare fills the reserve, also after it hung. What the
// reserve is receiving isn't ordered a second time when the player catches up.
func TestAThinLineFillsTheReserve(t *testing.T) {
	const often = 500 * time.Millisecond
	one := []sharedViewer{{every: often}}
	two := []sharedViewer{{every: often}, {at: sharedFilm / 2, every: often}}
	for _, tc := range []struct {
		name    string
		viewers []sharedViewer
		speed   float64
		hang    bool
	}{
		{"one viewer", one, 1.7, false},
		{"one viewer after the line hung", one, 1.7, true},
		{"two viewers", two, 2.7, false},
	} {
		for mode, parallel := range map[string]int{"batch": defaultPrefetchParallel, "rolling": defaultPrefetchParallel + 1} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				p := sharedPlay{viewers: tc.viewers, speed: tc.speed, parallel: parallel, length: 260 * time.Second}
				if tc.hang {
					p.hang, p.back = 40*time.Second, 75*time.Second
				}
				r := p.play(t)
				for i := range tc.viewers {
					// A line that carries everything once has far more by then.
					if got := r.ready(i, 250*time.Second); got < sharedDepth/2 {
						t.Errorf("viewer %d has %v ready after 250 s", i, got)
					}
				}
				if r.twice > r.total/10 {
					t.Errorf("%d of %d requests were repeated", r.twice, r.total)
				}
				if t.Failed() {
					t.Log(r)
				}
			})
		}
	}
}

// The near reading fills two viewers of one film evenly on a line that carries
// both. One of them reads all the time and the other waits for long reads: that
// must not give the first one every free place.
func TestNearReadingIsSharedByTwoViewers(t *testing.T) {
	const often = 500 * time.Millisecond
	for _, every := range []time.Duration{often, 3 * time.Second} {
		t.Run(every.String(), func(t *testing.T) {
			r := sharedPlay{
				viewers: []sharedViewer{{every: often}, {at: sharedFilm / 2, start: 10 * time.Second, every: every}},
				speed:   2.4, parallel: defaultPrefetchParallel, length: 125 * time.Second, near: 10 << 20,
			}.play(t)
			for _, at := range []time.Duration{60 * time.Second, 90 * time.Second, 120 * time.Second} {
				if a, b := r.ready(0, at), r.ready(1, at); min(a, b) < 5*time.Second || max(a, b) > min(a, b)+10*time.Second {
					t.Errorf("ready after %v: %v and %v", at, a, b)
				}
			}
			if t.Failed() {
				t.Log(r)
			}
		})
	}
}

// A line that just carries two viewers of one film. Neither has much in hand, so
// each article takes long: the players' own reads must not order again what is
// about to arrive.
func TestALineThatJustCarriesTwoViewers(t *testing.T) {
	const often = 500 * time.Millisecond
	for _, near := range []int64{1 << 20, 10 << 20} {
		t.Run(fmt.Sprintf("%d MiB", near>>20), func(t *testing.T) {
			r := sharedPlay{
				viewers: []sharedViewer{{every: often}, {at: sharedFilm / 2, every: often}},
				speed:   2.1, parallel: defaultPrefetchParallel, length: 200 * time.Second, near: near,
			}.play(t)
			if stood := max(r.dry[0], r.dry[1]); stood > 3*time.Second {
				t.Errorf("a picture stood still for %v\n%v", stood, r)
			}
		})
	}
}

// Several viewers ask for few articles again that each of them would not ask
// for again alone, also when two of them read at the same place.
func TestSeveralViewersRepeatFewRequests(t *testing.T) {
	const often = 500 * time.Millisecond
	for mode, parallel := range map[string]int{"batch": defaultPrefetchParallel, "rolling": defaultPrefetchParallel + 1} {
		play := func(t *testing.T, viewers ...sharedViewer) sharedResult {
			return sharedPlay{
				viewers: viewers, speed: 4, parallel: parallel, length: 200 * time.Second,
				hang: 130 * time.Second, back: 170 * time.Second,
			}.play(t)
		}
		first, second := sharedViewer{every: often}, sharedViewer{at: sharedFilm / 2, every: often}
		t.Run(mode, func(t *testing.T) {
			alone := play(t, first).twice + play(t, second).twice
			for name, viewers := range map[string][]sharedViewer{
				"two apart":                  {first, second},
				"two together and one apart": {first, first, second},
			} {
				if r := play(t, viewers...); r.twice > alone+r.total/40 {
					t.Errorf("%s: %d of %d requests were repeated, %d with one viewer at a time\n%v", name, r.twice, r.total, alone, r)
				}
			}
		})
	}
}

// A viewer who stops reading is filled once and then keeps nobody from the
// extension. One who joins or goes on reading is filled again.
func TestViewersComeAndGo(t *testing.T) {
	const often, seldom = 500 * time.Millisecond, 3 * time.Second
	type ready struct {
		viewer  int
		at, min time.Duration
	}
	for _, tc := range []struct {
		name          string
		first, second sharedViewer
		want          []ready
	}{
		{
			"the other one leaves while short", sharedViewer{every: often}, sharedViewer{every: seldom, stop: 25 * time.Second},
			[]ready{{1, 60 * time.Second, 50 * time.Second}, {0, 100 * time.Second, 2 * time.Minute}},
		},
		{
			"the other one pauses while short", sharedViewer{every: often}, sharedViewer{every: seldom, stop: 25 * time.Second, resume: 100 * time.Second},
			[]ready{{1, 60 * time.Second, 50 * time.Second}, {0, 99 * time.Second, 2 * time.Minute}, {1, 130 * time.Second, 45 * time.Second}},
		},
		{
			"the other one joins later", sharedViewer{every: often}, sharedViewer{every: seldom, start: 60 * time.Second},
			[]ready{{0, 60 * time.Second, 2 * time.Minute}, {1, 110 * time.Second, 45 * time.Second}, {0, 160 * time.Second, 2 * time.Minute}},
		},
		{
			"this one pauses and goes on", sharedViewer{every: often, stop: 60 * time.Second, resume: 100 * time.Second}, sharedViewer{every: seldom},
			[]ready{{1, 90 * time.Second, 45 * time.Second}, {0, 160 * time.Second, 2 * time.Minute}},
		},
	} {
		for mode, parallel := range map[string]int{"batch": defaultPrefetchParallel, "rolling": defaultPrefetchParallel + 1} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				tc.second.at = sharedFilm / 2
				r := sharedPlay{viewers: []sharedViewer{tc.first, tc.second}, speed: 4, parallel: parallel, length: 170 * time.Second}.play(t)
				for _, w := range tc.want {
					if got := r.ready(w.viewer, w.at); got < w.min {
						t.Errorf("viewer %d has %v ready after %v, want %v\n%v", w.viewer, got, w.at, w.min, r)
					}
				}
			})
		}
	}
}

// Articles that the read-ahead cannot have fail each range of one viewer. The
// other viewer is filled all the same.
func TestAFailingRangeHoldsUpOnlyItsViewer(t *testing.T) {
	for mode, parallel := range map[string]int{"batch": defaultPrefetchParallel, "rolling": defaultPrefetchParallel + 1} {
		t.Run(mode, func(t *testing.T) {
			const often = 500 * time.Millisecond
			first := int(sharedFilm.Seconds()) / 2 * sharedRate / filmPart
			gone := map[string]bool{}
			for i := first; i < 2*first; i++ {
				gone[postID(sharedName, i+1)] = true
			}
			r := sharedPlay{
				viewers: []sharedViewer{{every: often}, {at: sharedFilm / 2, every: often}},
				speed:   4, parallel: parallel, length: 90 * time.Second,
				refuse: func(id string) bool { return gone[id] },
			}.play(t)
			if got := r.ready(0, 80*time.Second); got < 75*time.Second {
				t.Errorf("the first viewer has %v ready after 80 s\n%v", got, r)
			}
		})
	}
}
