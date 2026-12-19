package stream

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/segcache"
)

// roomCache reports a set admissible room and can refuse writes or fail
// them otherwise.
type roomCache struct {
	*segcache.Cache
	room         atomic.Int64
	refuse, fail atomic.Bool
}

func (c *roomCache) AdmissibleRoom() int64 { return c.room.Load() }

func (c *roomCache) Put(releaseID string, segment int, data []byte) error {
	return c.PutParts(releaseID, segment, nil, data)
}

func (c *roomCache) PutParts(releaseID string, segment int, head, data []byte) error {
	switch {
	case c.refuse.Load():
		return segcache.ErrPoolFull
	case c.fail.Load():
		return errors.New("write: input/output error")
	}
	return c.Cache.PutParts(releaseID, segment, head, data)
}

const goalDepth = 5 << 20 // the depth goalSource sets up

// goalSource opens a source with a playing reader at 2 MiB and a rate that
// makes the depth goalDepth, whose play-ahead loop has not started, so tests
// drive one plan or one batch at a time.
func goalSource(t *testing.T, f *fakeFetcher, e *Engine, name string) *source {
	t.Helper()
	doc := post(t, f, playPart, postFile{name: name, data: mkvBytes(41, playSize)})
	src := openSource(t, e, name, doc).(*source)
	playRead(t, src, 2<<20) // no rate yet: no loop starts
	src.playRate.Store(goalDepth / int64(e.playbackReadAhead().Seconds()))
	return src
}

func goalCursor(t *testing.T, src *source) *cursor {
	t.Helper()
	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.cursors) != 1 {
		t.Fatalf("%d readers, want 1", len(src.cursors))
	}
	return src.cursors[0]
}

// setGoal installs a goal without waking the loop.
func setGoal(src *source, from, end int64) *readAheadGoal {
	g := &readAheadGoal{}
	g.span.Store(&goalSpan{from: from, end: end})
	src.playGoal.Store(g)
	return g
}

// For a reader inside the goal: planned end = min(goal end, max(depth end,
// uncovered start + room share)). The goal always caps; only the part beyond
// the depth is bounded by the room, so unknown or no room keeps the depth.
func TestReadAheadGoalTarget(t *testing.T) {
	f := newFakeFetcher()
	cache := &roomCache{Cache: openCache(t, 1<<30)}
	e := playEngine(t, f, cache)
	src := goalSource(t, f, e, "goal.mkv")
	c := goalCursor(t, src)
	today := c.next + src.playAheadBytes()
	if src.playAheadBytes() < goalDepth-1<<10 || today >= 16<<20 {
		t.Fatalf("depth %d from %d: the fixture needs room for a goal past it", src.playAheadBytes(), c.next)
	}
	other := &source{} // a second playing viewer, for the share
	type goal struct{ from, end int64 }
	for _, tc := range []struct {
		name      string
		goal      *goal
		room      int64
		viewers   int
		refusedAt int64 // room when the extension was refused; -1 none
		want      func(from int64) int64
		wantGoal  bool
		wantLatch bool
	}{
		{name: "no goal", room: 64 << 20, refusedAt: -1, want: func(int64) int64 { return today }},
		{name: "room unknown or none keeps the depth", goal: &goal{0, 20 << 20}, refusedAt: -1, wantGoal: true,
			want: func(int64) int64 { return today }},
		{name: "ample room reaches the goal", goal: &goal{0, 20 << 20}, room: 64 << 20, refusedAt: -1, wantGoal: true,
			want: func(int64) int64 { return 20 << 20 }},
		{name: "short room bounds the extension", goal: &goal{0, 20 << 20}, room: 8 << 20, refusedAt: -1, wantGoal: true,
			want: func(from int64) int64 { return from + 8<<20 }},
		{name: "room below the depth keeps the depth", goal: &goal{0, 20 << 20}, room: 1 << 20, refusedAt: -1, wantGoal: true,
			want: func(int64) int64 { return today }},
		{name: "two viewers share the room", goal: &goal{0, 20 << 20}, room: 16 << 20, viewers: 2, refusedAt: -1, wantGoal: true,
			want: func(from int64) int64 { return from + 8<<20 }},
		{name: "a goal short of the depth caps it", goal: &goal{0, today - 1}, room: 64 << 20, refusedAt: -1, wantGoal: true,
			want: func(int64) int64 { return today - 1 }},
		{name: "reader behind the goal (a seek back)", goal: &goal{c.next + 1, 20 << 20}, room: 64 << 20, refusedAt: -1,
			want: func(int64) int64 { return today }},
		{name: "reader past the goal (a seek on)", goal: &goal{0, c.next}, room: 64 << 20, refusedAt: -1,
			want: func(int64) int64 { return today }},
		{name: "goal past the end of the file", goal: &goal{0, 100 << 20}, room: 1 << 30, refusedAt: -1, wantGoal: true,
			want: func(int64) int64 { return playSize }},
		{name: "refused, no more room since", goal: &goal{0, 20 << 20}, room: 8 << 20, refusedAt: 8 << 20, wantGoal: true,
			want: func(int64) int64 { return today }, wantLatch: true},
		{name: "refused, more room since", goal: &goal{0, 20 << 20}, room: 8<<20 + 1, refusedAt: 8 << 20, wantGoal: true,
			want: func(from int64) int64 { return from + 8<<20 + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var g *readAheadGoal
			src.playGoal.Store(nil)
			if tc.goal != nil {
				g = setGoal(src, tc.goal.from, tc.goal.end)
				g.refused.Store(tc.refusedAt + 1)
			}
			cache.room.Store(tc.room)
			e.playSources.Delete(src)
			e.playSources.Delete(other)
			if tc.viewers == 2 {
				now := time.Now().UnixNano()
				src.lastRead.Store(now)
				other.lastRead.Store(now)
				e.playSources.Store(src, struct{}{})
				e.playSources.Store(other, struct{}{})
				defer e.playSources.Delete(src)
				defer e.playSources.Delete(other)
			}
			got, ok := src.playTarget()
			if !ok || got.c != c {
				t.Fatalf("target %v for reader %p, want one for %p", ok, got.c, c)
			}
			if want := tc.want(got.from); got.to != want {
				t.Fatalf("target end %d, want %d (from %d, depth end %d)", got.to, want, got.from, today)
			}
			if (got.goal != nil) != tc.wantGoal || got.goal != nil && got.goal != g {
				t.Fatalf("plan goal %p, want the goal: %v", got.goal, tc.wantGoal)
			}
			if wantExt := min(today, got.to); got.ext != wantExt {
				t.Fatalf("extension starts at %d, want %d", got.ext, wantExt)
			}
			if g != nil {
				if latched := g.refused.Load() > 0; latched != tc.wantLatch {
					t.Fatalf("refusal latch %v, want %v", latched, tc.wantLatch)
				}
			}
		})
	}
}

// A reader inside a goal starts the fill without the minimum consumption
// other readers need; a reader outside it still needs it.
func TestReadAheadGoalReaderNeedsNoMinimumConsumption(t *testing.T) {
	f := newFakeFetcher()
	e := playEngine(t, f, &roomCache{Cache: openCache(t, 1<<30)})
	src := goalSource(t, f, e, "start.mkv")
	c := goalCursor(t, src)
	src.mu.Lock()
	c.consumed = 0 // just opened at the playhead
	src.mu.Unlock()
	for _, tc := range []struct {
		name string
		goal bool
		from int64
		want bool
	}{
		{"no goal", false, 0, false},
		{"reader inside the goal", true, 0, true},
		{"reader outside the goal", true, c.next + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src.playGoal.Store(nil)
			if tc.goal {
				setGoal(src, tc.from, 20<<20)
			}
			if _, ok := src.playTarget(); ok != tc.want {
				t.Fatalf("target %v, want %v", ok, tc.want)
			}
		})
	}
}

// One goal object lives from the first goal to its withdrawal, so a refusal
// of its extension survives the reports that move it, and goes with it.
func TestSetReadAheadGoal(t *testing.T) {
	f := newFakeFetcher()
	e := playEngine(t, f, openCache(t, 1<<30))
	src := goalSource(t, f, e, "set.mkv")
	if !src.SetReadAheadGoal(1<<20, 10<<20) {
		t.Fatal("a source with a cache refused the goal")
	}
	g := src.playGoal.Load()
	if sp := g.span.Load(); sp.from != 1<<20 || sp.end != 10<<20 {
		t.Fatalf("goal %+v", sp)
	}
	g.refused.Store(1)
	src.SetReadAheadGoal(2<<20, 11<<20)
	if src.playGoal.Load() != g || g.span.Load().from != 2<<20 || g.refused.Load() != 1 {
		t.Fatal("a moving goal lost its identity or its refusal")
	}
	if !src.SetReadAheadGoal(1<<20, 1<<20) || src.playGoal.Load() != nil {
		t.Fatal("an empty goal did not withdraw it")
	}
	src.SetReadAheadGoal(1<<20, 10<<20)
	if ng := src.playGoal.Load(); ng == g || ng.refused.Load() != 0 {
		t.Fatal("a goal after a withdrawal kept the old refusal")
	}

	bare := newTestEngine(t, f, nil, Options{PlaybackReadAhead: 5 * time.Minute})
	doc := post(t, f, playPart, postFile{name: "bare.mkv", data: mkvBytes(42, playSize)})
	if openSource(t, bare, "bare", doc).(*source).SetReadAheadGoal(0, 10<<20) {
		t.Fatal("a source without a cache took the goal")
	}
}

// A refusal by the cache's admission ends extension work at once, with
// nothing counted, and stops the extension until the cache reports more room;
// the depth handles a refusal as it always did, and any other write error is
// left alone everywhere.
func TestReadAheadGoalRefusalStopsOnlyTheExtension(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		for _, tc := range []struct {
			name           string
			goal, extended bool // a goal; the depth already covered
			fail           bool // an ordinary write error instead
			noRoom         bool
			stops          bool
		}{
			{name: "extension refused", goal: true, extended: true, stops: true},
			{name: "depth refused (no room for an extension)", goal: true, noRoom: true},
			{name: "extension write error", goal: true, extended: true, fail: true},
			{name: "depth, then a refused extension", goal: true, stops: true},
			{name: "no goal refused"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := newFakeFetcher()
				cache := &roomCache{Cache: openCache(t, 1<<30)}
				if !tc.noRoom {
					cache.room.Store(64 << 20)
				}
				straddle := mode == "rolling" && tc.stops && !tc.extended
				var e *Engine
				switch {
				case mode == "batch":
					e = playEngine(t, f, cache)
				case straddle:
					// One chunk at a time, so the chunks finish in order.
					e = newTestEngine(t, f, cache, Options{
						HotBufferBytes: 8 << 20, ReadAheadMin: 1 << 20, ReadAheadMax: 1 << 20,
						PlaybackReadAhead: 40 * time.Minute, ReadAheadParallel: 16, PrefetchParallel: 1, Retries: -1,
					})
				default:
					e = rollingEngine(t, f, cache)
				}
				src := goalSource(t, f, e, "refuse.mkv")
				c := goalCursor(t, src)
				var g *readAheadGoal
				if tc.goal {
					g = setGoal(src, 0, 20<<20)
				}
				ext := c.next + src.playAheadBytes()
				if tc.extended || straddle {
					src.mu.Lock()
					c.playNext = ext
					if straddle {
						c.playNext = ext - playPart // the next chunk crosses the depth end
					}
					src.mu.Unlock()
				}
				start := c.playNext
				if tc.fail {
					cache.fail.Store(true)
				} else {
					cache.refuse.Store(true)
				}
				var err error
				if mode == "batch" {
					_, err = src.playAheadBatch()
					if tc.goal && !tc.extended && !tc.noRoom {
						// The depth goes as its own batch, refusals ignored.
						src.mu.Lock()
						scheduled := c.playNext
						src.mu.Unlock()
						if err != nil || scheduled != ext {
							t.Fatalf("depth batch: err %v, scheduled to %d, want %d", err, scheduled, ext)
						}
						start = ext
						_, err = src.playAheadBatch()
					}
				} else {
					_, err = src.playAheadRun()
				}
				src.mu.Lock()
				scheduled := c.playNext
				src.mu.Unlock()
				if straddle {
					if !errors.Is(err, errNotStored) || scheduled != ext {
						t.Fatalf("run ended with %v, scheduled to %d; want the refusal after the depth end %d", err, scheduled, ext)
					}
					return
				}
				if !tc.stops {
					if err != nil || scheduled <= start {
						t.Fatalf("err %v, scheduled %d from %d; want the fill as before", err, scheduled, start)
					}
					if g != nil && g.refused.Load() != 0 {
						t.Fatal("the extension was stopped")
					}
					return
				}
				if !errors.Is(err, errNotStored) {
					t.Fatalf("fill ended with %v, want the typed refusal", err)
				}
				if scheduled != start {
					t.Fatalf("refused bytes counted: scheduled %d from %d", scheduled, start)
				}
				if got := g.refused.Load(); got != 64<<20+1 {
					t.Fatalf("latch %d, want the room at the refusal", got)
				}
				if p, ok := src.playTarget(); !ok || p.to != ext {
					t.Fatalf("target %+v, want the depth only, to %d", p, ext)
				}
				cache.room.Store(64<<20 + 1)
				if p, ok := src.playTarget(); !ok || p.to <= ext {
					t.Fatalf("target %+v once the cache reported more room, want past %d", p, ext)
				}
			})
		}
	}
}

// With a goal, the reported lead is what the disk cache was confirmed to
// hold, contiguous from the most recent reader: an article missing at the
// source stops it although scheduling passes it, and a new reader with
// nothing held reports none. Without a goal it is the scheduled lead, as
// before.
func TestReadAheadReportsOnlyVerifiedBytes(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(mode, func(t *testing.T) {
			f := newFakeFetcher()
			cache := openCache(t, 1<<30)
			var e *Engine
			if mode == "batch" {
				e = playEngine(t, f, cache)
			} else {
				e = rollingEngine(t, f, cache)
			}
			src := goalSource(t, f, e, "gaps.mkv")
			c := goalCursor(t, src)
			setGoal(src, 0, 20<<20)
			// Parts are 256 KiB, numbered from 1: part 17 starts at 4 MiB,
			// part 25 at 6 MiB, both inside the first fill from 2 MiB.
			f.setMissing(postID("gaps.mkv", 17))
			f.setMissing(postID("gaps.mkv", 25))
			// The near window right after the reader is on disk once the
			// near read-ahead has written it through.
			waitFor(t, "the near window on disk", func() bool { return onDisk(src, cache, 2<<20, 1<<20) })
			p, ok := src.playPlan()
			if !ok || p.to <= 6<<20+playPart {
				t.Fatalf("plan to %d: the fixture needs both gaps inside it", p.to)
			}
			var err error
			for again, n := true, 0; again && err == nil && n < 64; n++ {
				if mode == "batch" {
					again, err = src.playAheadBatch()
				} else {
					again, err = src.playAheadRun()
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			src.mu.Lock()
			scheduled := c.playNext
			src.mu.Unlock()
			if scheduled < p.to {
				t.Fatalf("scheduling stopped at %d, before the plan's end %d", scheduled, p.to)
			}
			at := func(next int64) int64 {
				src.mu.Lock()
				c.next = next
				src.mu.Unlock()
				src.advanceKept(c)
				return src.BufferedAhead()
			}
			if got := at(2 << 20); got != 2<<20 {
				t.Fatalf("lead %d from 2 MiB, want 2 MiB (to the gap at 4 MiB)", got)
			}
			if got := at(5 << 20); got != 1<<20 {
				t.Fatalf("lead %d past the first gap, want 1 MiB (to the gap at 6 MiB)", got)
			}
			const past = 6<<20 + 512<<10
			if got := at(past); got != scheduled-past {
				t.Fatalf("lead %d past both gaps, want %d", got, scheduled-past)
			}
			// A seek: the new reader holds nothing yet.
			src.mu.Lock()
			seek := &cursor{next: 18 << 20, used: time.Now()}
			src.cursors = append(src.cursors, seek)
			src.mu.Unlock()
			if got := src.BufferedAhead(); got != 0 {
				t.Fatalf("lead %d for a new reader with nothing held, want 0", got)
			}
			// Without a goal: the scheduled lead of the reader that has one.
			src.playGoal.Store(nil)
			if got := src.BufferedAhead(); got != scheduled-past {
				t.Fatalf("lead %d without a goal, want the scheduled %d", got, scheduled-past)
			}
		})
	}
}

// Withdrawing the goal stops work toward it at the next re-plan.
func TestReadAheadGoalWithdrawalStopsItsWork(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(mode, func(t *testing.T) { testGoalWithdrawal(t, mode) })
	}
}

func testGoalWithdrawal(t *testing.T, mode string) {
	f := newScriptedFetcher()
	f.stall[postID("withdraw.mkv", 30)] = true // inside the extension
	cache := &roomCache{Cache: openCache(t, 1<<30)}
	cache.room.Store(64 << 20)
	var e *Engine
	if mode == "batch" {
		e = playEngine(t, f, cache)
	} else {
		e = rollingEngine(t, f, cache)
	}
	src := goalSource(t, f.fakeFetcher, e, "withdraw.mkv")
	c := goalCursor(t, src)
	setGoal(src, 0, 20<<20)
	src.mu.Lock()
	c.playNext = c.next + src.playAheadBytes() // only the extension is left
	src.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		run := src.playAheadBatch
		if mode == "rolling" {
			run = src.playAheadRun
		}
		again, err := run()
		if err == nil && !again {
			err = errors.New("the work did not ask to plan again")
		}
		done <- err
	}()
	waitFor(t, "the extension batch to reach the stalled article", func() bool { return f.stalled.Load() > 0 })
	src.SetReadAheadGoal(0, 0)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("work toward a withdrawn goal went on")
	}
}
