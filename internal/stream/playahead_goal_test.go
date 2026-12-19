package stream

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/segcache"
)

// roomCache reports a set admissible room and can refuse writes, take them
// without keeping them (as for a blocked release) or fail them otherwise.
type roomCache struct {
	*segcache.Cache
	room                  atomic.Int64
	refuse, discard, fail atomic.Bool
}

func (c *roomCache) AdmissibleRoom() int64 { return c.room.Load() }

func (c *roomCache) Put(releaseID string, segment int, data []byte) error {
	return c.PutParts(releaseID, segment, nil, data)
}

func (c *roomCache) PutParts(releaseID string, segment int, head, data []byte) error {
	switch {
	case c.refuse.Load():
		return segcache.ErrPoolFull
	case c.discard.Load():
		return nil
	case c.fail.Load():
		return errors.New("write: input/output error")
	}
	return c.Cache.PutParts(releaseID, segment, head, data)
}

// goalSource opens a source with a playing reader at 2 MiB and a known rate
// whose play-ahead loop has not started, so tests drive one plan or one
// batch at a time.
func goalSource(t *testing.T, f *fakeFetcher, e *Engine, name string) *source {
	t.Helper()
	doc := post(t, f, playPart, postFile{name: name, data: mkvBytes(41, playSize)})
	src := openSource(t, e, name, doc).(*source)
	playRead(t, src, 2<<20) // no rate yet: no loop starts
	src.playRate.Store(playSize / int64(playDuration.Seconds()))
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

// The goal replaces the depth only where it reaches further, and only by as
// many new bytes as this source's share of the admissible room: an unknown
// or used-up room fills exactly as without a goal.
func TestReadAheadGoalIsBoundedByTheRoom(t *testing.T) {
	f := newFakeFetcher()
	cache := &roomCache{Cache: openCache(t, 1<<30)}
	e := playEngine(t, f, cache)
	src := goalSource(t, f, e, "goal.mkv")
	c := goalCursor(t, src)
	depth := src.playAheadBytes()
	today := c.next + depth
	if depth <= 0 || today >= 20<<20 {
		t.Fatalf("depth %d from %d: the fixture needs room for a goal past it", depth, c.next)
	}
	other := &source{} // a second playing viewer, for the share
	for _, tc := range []struct {
		name       string
		goal       *readAheadGoal
		room       int64
		viewers    int
		refusedAt  int64 // room when a write was refused; -1 none
		wantTarget bool
		want       func(from int64) int64
		wantLatch  bool
	}{
		{name: "no goal", room: 64 << 20, refusedAt: -1, wantTarget: true,
			want: func(int64) int64 { return today }},
		{name: "room unknown or used up", goal: &readAheadGoal{0, 20 << 20}, refusedAt: -1, wantTarget: true,
			want: func(int64) int64 { return today }},
		{name: "ample room", goal: &readAheadGoal{0, 20 << 20}, room: 64 << 20, refusedAt: -1, wantTarget: true,
			want: func(int64) int64 { return 20 << 20 }},
		{name: "short room", goal: &readAheadGoal{0, 20 << 20}, room: 8 << 20, refusedAt: -1, wantTarget: true,
			want: func(from int64) int64 { return from + 8<<20 }},
		{name: "two viewers share the room", goal: &readAheadGoal{0, 20 << 20}, room: 16 << 20, viewers: 2, refusedAt: -1, wantTarget: true,
			want: func(from int64) int64 { return from + 8<<20 }},
		{name: "goal short of the depth", goal: &readAheadGoal{0, today - 1}, room: 64 << 20, refusedAt: -1, wantTarget: true,
			want: func(int64) int64 { return today }},
		{name: "reader behind the goal (a seek back)", goal: &readAheadGoal{c.next + 1, 20 << 20}, room: 64 << 20, refusedAt: -1, wantTarget: true,
			want: func(int64) int64 { return today }},
		{name: "reader past the goal (a seek on)", goal: &readAheadGoal{0, c.next}, room: 64 << 20, refusedAt: -1, wantTarget: true,
			want: func(int64) int64 { return today }},
		{name: "goal past the end of the file", goal: &readAheadGoal{0, 100 << 20}, room: 1 << 30, refusedAt: -1, wantTarget: true,
			want: func(int64) int64 { return playSize }},
		{name: "refused, no more room since", goal: &readAheadGoal{0, 20 << 20}, room: 8 << 20, refusedAt: 8 << 20,
			wantLatch: true},
		{name: "refused, more room since", goal: &readAheadGoal{0, 20 << 20}, room: 8<<20 + 1, refusedAt: 8 << 20, wantTarget: true,
			want: func(from int64) int64 { return from + 8<<20 + 1 }},
		{name: "refused, goal since cleared", room: 0, refusedAt: 0, wantTarget: true,
			want: func(int64) int64 { return today }, wantLatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src.playGoal.Store(tc.goal)
			cache.room.Store(tc.room)
			src.playRefused.Store(tc.refusedAt + 1)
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
			got, from, to, ok := src.playTarget()
			if ok != tc.wantTarget {
				t.Fatalf("target %v, want %v", ok, tc.wantTarget)
			}
			if ok {
				if got != c {
					t.Fatal("planned for another reader")
				}
				if want := tc.want(from); to != want {
					t.Fatalf("target end %d, want %d (from %d, depth end %d)", to, want, from, today)
				}
			}
			if latched := src.playRefused.Load() > 0; latched != tc.wantLatch {
				t.Fatalf("refusal latch %v, want %v", latched, tc.wantLatch)
			}
		})
	}
}

func TestSetReadAheadGoal(t *testing.T) {
	f := newFakeFetcher()
	e := playEngine(t, f, openCache(t, 1<<30))
	src := goalSource(t, f, e, "set.mkv")
	if !src.SetReadAheadGoal(1<<20, 10<<20) {
		t.Fatal("a source with a cache refused the goal")
	}
	if g := src.playGoal.Load(); g == nil || g.from != 1<<20 || g.end != 10<<20 {
		t.Fatalf("goal %+v", g)
	}
	if !src.SetReadAheadGoal(1<<20, 1<<20) || src.playGoal.Load() != nil {
		t.Fatal("an empty goal did not clear it")
	}

	bare := newTestEngine(t, f, nil, Options{PlaybackReadAhead: 5 * time.Minute})
	doc := post(t, f, playPart, postFile{name: "bare.mkv", data: mkvBytes(42, playSize)})
	if openSource(t, bare, "bare", doc).(*source).SetReadAheadGoal(0, 10<<20) {
		t.Fatal("a source without a cache took the goal")
	}
}

// While a goal applies, a write the cache's admission refuses, or takes
// without keeping, ends the fill at once with nothing counted, and holds it
// until the cache reports more room. Without a goal a refusal is ignored as
// before, and so is any other write error, goal or not, and a refusal while
// the room is unknown (a shared cache), which is today's play-ahead.
func TestReadAheadGoalRefusedWriteStopsTheFill(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		for _, how := range []string{"refused", "not kept", "other write error", "refused, room unknown"} {
			for _, withGoal := range []bool{true, false} {
				name := mode + "/" + how
				if !withGoal {
					name += "/no goal"
				}
				t.Run(name, func(t *testing.T) {
					f := newFakeFetcher()
					cache := &roomCache{Cache: openCache(t, 1<<30)}
					cache.room.Store(64 << 20)
					if how == "refused, room unknown" {
						cache.room.Store(0)
					}
					var e *Engine
					if mode == "batch" {
						e = playEngine(t, f, cache)
					} else {
						e = rollingEngine(t, f, cache)
					}
					src := goalSource(t, f, e, "refuse.mkv")
					c := goalCursor(t, src)
					if withGoal {
						src.playGoal.Store(&readAheadGoal{0, 20 << 20})
					}
					switch how {
					case "refused", "refused, room unknown":
						cache.refuse.Store(true)
					case "not kept":
						cache.discard.Store(true)
					default:
						cache.fail.Store(true)
					}
					var err error
					if mode == "batch" {
						_, err = src.playAheadBatch()
					} else {
						_, err = src.playAheadRun()
					}
					src.mu.Lock()
					scheduled := c.playNext
					src.mu.Unlock()
					if !withGoal || how == "other write error" || how == "not kept" || how == "refused, room unknown" {
						if err != nil || scheduled == 0 {
							t.Fatalf("err %v, scheduled to %d; want the fill as before", err, scheduled)
						}
						if src.playRefused.Load() != 0 {
							t.Fatal("the latch was set")
						}
						return
					}
					if !errors.Is(err, errNotStored) {
						t.Fatalf("fill ended with %v, want the typed refusal", err)
					}
					if scheduled != 0 || src.BufferedAhead() != 0 {
						t.Fatalf("refused bytes counted: scheduled %d, buffered %d", scheduled, src.BufferedAhead())
					}
					if got := src.playRefused.Load(); got != 64<<20+1 {
						t.Fatalf("latch %d, want the room at the refusal", got)
					}
					if _, _, _, ok := src.playTarget(); ok {
						t.Fatal("planned again with no more room reported")
					}
					cache.room.Store(64<<20 + 1)
					if _, _, _, ok := src.playTarget(); !ok {
						t.Fatal("no plan once the cache reported more room")
					}
				})
			}
		}
	}
}

// The fill moves past an article missing at the source, but the lead it
// reports stops at the first such gap ahead of the reader.
func TestReadAheadReportsOnlyContiguousVerifiedBytes(t *testing.T) {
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
			// Parts are 256 KiB, numbered from 1: part 17 starts at 4 MiB,
			// part 25 at 6 MiB, both inside the first fill from 2 MiB.
			f.setMissing(postID("gaps.mkv", 17))
			f.setMissing(postID("gaps.mkv", 25))
			_, _, to, ok := src.playPlan()
			if !ok || to <= 6<<20+playPart {
				t.Fatalf("plan to %d: the fixture needs both gaps inside it", to)
			}
			var err error
			if mode == "batch" {
				_, err = src.playAheadBatch()
			} else {
				for again := true; again && err == nil; {
					again, err = src.playAheadRun()
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			src.mu.Lock()
			scheduled := c.playNext
			src.mu.Unlock()
			if scheduled < to {
				t.Fatalf("scheduling stopped at %d, before the plan's end %d", scheduled, to)
			}
			at := func(next int64) int64 {
				src.mu.Lock()
				c.next = next
				src.mu.Unlock()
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
		})
	}
}
