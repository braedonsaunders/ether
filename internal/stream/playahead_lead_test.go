package stream

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// roomCache reports a set admissible room.
type roomCache struct {
	memSegmentCache
	room atomic.Int64
}

func (c *roomCache) AdmissibleRoom() int64 { return c.room.Load() }

const goalDepth = 5 << 20 // the depth goalSource sets up

// goalSource opens a source with a playing reader at 2 MiB and a rate that
// makes the depth goalDepth, whose play-ahead loop has not started, so tests
// drive one plan at a time.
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

func TestReadAheadLeadTarget(t *testing.T) {
	synctest.Test(t, testLeadTarget)
}
func testLeadTarget(t *testing.T) {
	f := newFakeFetcher()
	cache := &roomCache{}
	e := playEngine(t, f, cache)
	src := goalSource(t, f, e, "lead.mkv")
	c := goalCursor(t, src)
	today := c.next + src.playAheadBytes()
	if src.playAheadBytes() < goalDepth-1<<10 || today >= 16<<20 {
		t.Fatalf("depth %d from %d: the fixture needs room for a lead past it", src.playAheadBytes(), c.next)
	}
	other, _ := coveredSource(e)
	for _, tc := range []struct {
		name                    string
		lead, room, other, want int64
	}{
		{"no lead", 0, 64 << 20, -1, today},
		{"room unknown or none keeps the depth", 18 << 20, 0, -1, today},
		{"ample room reaches the lead", 18 << 20, 64 << 20, -1, c.next + 18<<20},
		{"short room bounds the extension", 18 << 20, 8 << 20, -1, today + 8<<20},
		{"room below the depth", 18 << 20, 1 << 20, -1, today + 1<<20},
		{"two viewers with leads split the room", 18 << 20, 16 << 20, 1, today + 8<<20},
		{"a viewer without a lead takes no share", 18 << 20, 16 << 20, 0, c.next + 18<<20},
		{"short lead keeps the depth", today - c.next - 1, 64 << 20, -1, today},
		{"lead equal to depth", today - c.next, 64 << 20, -1, today},
		{"a lead past the end of the file", 100 << 20, 1 << 30, -1, playSize},
	} {
		src.playLead.Store(tc.lead)
		cache.room.Store(tc.room)
		e.playSources.Delete(other)
		if tc.other >= 0 {
			other.playLead.Store(tc.other)
			e.playSources.Store(other, struct{}{})
		}
		got, from, to, _ := src.playTarget()
		if got != c || to != tc.want {
			t.Errorf("%s: reader %p range [%d,%d), want %p ending at %d", tc.name, got, from, to, c, tc.want)
		}
	}
}

func TestReadAheadLeadReaderSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
		cache := &roomCache{}
		cache.room.Store(10 << 20)
		src := goalSource(t, f.fakeFetcher, playEngine(t, f, cache), "start.mkv")
		c := goalCursor(t, src)
		synctest.Wait()
		src.playLead.Store(20 << 20)
		c.consumed = 0
		if got, _, _, _ := src.playTarget(); got != nil {
			t.Error("cold reader took fill")
		}
		c.consumed = playMinConsumed
		go src.playAheadBatch()
		synctest.Wait()
		if f.stalled.Load() == 0 {
			t.Fatal("no batch")
		}
		for _, off := range []int64{playSize - 1<<20, 10 << 20} {
			time.Sleep(time.Nanosecond)
			side := &cursor{next: off, used: time.Now(), consumed: 1024}
			src.mu.Lock()
			src.cursors = append(src.cursors, side)
			src.mu.Unlock()
			time.Sleep(playReplan)
			synctest.Wait()
			if got, _, _, _ := src.playTarget(); got != c || f.canceled.Load() != 0 {
				t.Error("short side read took fill")
			}
		}
		src.mu.Lock()
		seek := src.cursors[2]
		seek.consumed = playMinConsumed
		src.mu.Unlock()
		time.Sleep(playReplan)
		synctest.Wait()
		if got, _, _, _ := src.playTarget(); got != seek || f.canceled.Load() == 0 {
			t.Error("seek did not move fill")
		}
		src.plan.rarGap = true
		src.plan.lay = &layout{ext: []extent{{inner: 12 << 20, size: 1 << 20}, {}}}
		if _, _, end, _ := src.playTarget(); end != 12<<20 {
			t.Errorf("planned past gap: %d", end)
		}
	})
}

// 0 withdraws the lead; a source without a cache takes none.
func TestSetReadAheadLead(t *testing.T) {
	f := newFakeFetcher()
	e := playEngine(t, f, openCache(t, 1<<30))
	src := goalSource(t, f, e, "set.mkv")
	if !src.SetReadAheadLead(9<<20) || src.playLead.Load() != 9<<20 {
		t.Fatalf("lead %d, want 9 MiB", src.playLead.Load())
	}
	if src.SetReadAheadLead(0) || src.playLead.Load() != 0 {
		t.Fatal("0 did not withdraw the lead")
	}
	if src.SetReadAheadLead(-1) || src.playLead.Load() != 0 {
		t.Fatal("negative lead accepted")
	}

	bare := newTestEngine(t, f, nil, Options{PlaybackReadAhead: 5 * time.Minute})
	doc := post(t, f, playPart, postFile{name: "bare.mkv", data: mkvBytes(42, playSize)})
	if openSource(t, bare, "bare", doc).(*source).SetReadAheadLead(10 << 20) {
		t.Fatal("a source without a cache took the lead")
	}
}

func TestReadAheadLeadIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeFetcher()
		src := goalSource(t, f, playEngine(t, f, &roomCache{}), "idle.mkv")
		c := goalCursor(t, src)
		src.playLead.Store(10 << 20)
		check := func(want bool) {
			t.Helper()
			if got, _, _, _ := src.playTarget(); (got != nil) != want {
				t.Fatalf("target %v, want %v", got != nil, want)
			}
		}
		check(true)
		time.Sleep(playIdle - time.Nanosecond)
		check(true)
		time.Sleep(time.Nanosecond)
		check(false)
		time.Sleep(time.Second)
		check(false)
		c.used = time.Now()
		check(true)
	})
}

// No articles are needed when stepping coverage through a large file.
func coveredSource(e *Engine) (*source, *cursor) {
	c := &cursor{next: 2 << 20, consumed: playMinConsumed, used: time.Now()}
	s := &source{e: e, plan: &plan{size: 32 << 30}, cursors: []*cursor{c}}
	s.lastRead.Store(c.used.UnixNano())
	s.playRate.Store(1 << 20)
	s.playLead.Store(10 << 30)
	e.playSources.Store(s, struct{}{})
	c.playNext = c.next + s.playAheadBytes()
	return s, c
}

func TestReadAheadLeadTotalShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, order := range []string{"0000011111", "1111100000", "0101010101"} {
			cache := &roomCache{}
			cache.room.Store(16 << 20)
			e := playEngine(t, newFakeFetcher(), cache)
			a, ac := coveredSource(e)
			b, bc := coveredSource(e)
			base := ac.playNext
			for _, id := range order {
				s := []*source{a, b}[id-'0']
				c, from, to, _ := s.playTarget()
				if c == nil || max(from, to) != base+8<<20 {
					t.Fatalf("%s reader %c: target %d past depth, want 8 MiB", order, id, to-base)
				}
				n := min(max(0, to-from), 4<<20)
				c.playNext += n
				if cache.room.Add(-n) < 0 {
					t.Fatal("overspent room")
				}
			}
			if ac.playNext != base+8<<20 || bc.playNext != ac.playNext || cache.room.Load() != 0 {
				t.Fatal("unequal final coverage")
			}
		}
	})
}

func TestReadAheadLeadShareChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &roomCache{}
		cache.room.Store(5_000_000_000)
		e := playEngine(t, newFakeFetcher(), cache)
		a, c := coveredSource(e)
		b, d := coveredSource(e)
		for range 3 {
			coveredSource(e)
		}
		base := c.playNext
		check := func(s *source, want int64) {
			t.Helper()
			got, _, to, _ := s.playTarget()
			if got == nil || to != base+want {
				t.Fatalf("end %d past depth, want %d", to-base, want)
			}
		}
		check(a, 1_000_000_000)
		// A had already filled 3 GB when four others joined.
		c.playNext += 3_000_000_000
		cache.room.Store(2_000_000_000)
		check(b, 500_000_000)
		if _, from, to, _ := a.playTarget(); to > from {
			t.Fatal("over share and still extending")
		}
		a.playPaused.Store(true)
		check(b, 500_000_000)
		a.playPaused.Store(false)
		c.playNext = base
		check(b, 400_000_000)
		a.playLead.Store(0)
		check(b, 500_000_000)
		e.playSources.Delete(a)
		check(b, 500_000_000)
		d.playNext += 400_000_000
		cache.room.Store(1_600_000_000)
		d.next += 100_000_000
		check(b, 575_000_000)
		seek := &cursor{next: 12 << 30, consumed: playMinConsumed, used: d.used.Add(time.Second)}
		seek.playNext = seek.next + b.playAheadBytes()
		b.cursors = append(b.cursors, seek)
		check(b, 12<<30-(2<<20)+400_000_000)
		d.used = seek.used.Add(time.Second)
		check(b, 575_000_000)
	})
}

type fillingCache struct{ roomCache }

func (c *fillingCache) Put(id string, seg int, data []byte) error {
	c.room.Add(-playPart)
	return c.memSegmentCache.Put(id, seg, data)
}

type firstStall struct {
	*stallFetcher
	first string
}

func (f *firstStall) BodyPart(ctx context.Context, id string, groups []string, p core.Priority) ([]byte, core.ArticlePart, error) {
	if id == f.first {
		return f.stallFetcher.BodyPart(ctx, id, groups, p)
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, p)
}

// Delay the oldest article while the other slots finish. Even before
// coverage catches up, the rolling frontier must stay inside the share.
func TestReadAheadLeadDispatch(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const name = "dispatch.mkv"
				f := &firstStall{&stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}, postID(name, 6<<20/playPart+1)}
				cache := &fillingCache{}
				e := playEngine(t, f, cache)
				if mode == "rolling" {
					e = rollingEngine(t, f, cache)
				}
				e.UpdatePlaybackReadAhead(4 * time.Second)
				s := goalSource(t, f.fakeFetcher, e, name)
				synctest.Wait()
				c := goalCursor(t, s)
				c.consumed = playMinConsumed
				s.playRate.Store(1 << 20)
				c.playNext = c.next + s.playAheadBytes()
				s.playLead.Store(20 << 20)
				e.playSources.Store(s, struct{}{})
				coveredSource(e)
				cache.room.Store(16 << 20)
				f.resetCounts()
				s.kickPlayAhead()
				synctest.Wait()
				if f.stalled.Load() != 1 {
					t.Fatal("oldest article did not stall")
				}
				for n := 10<<20/playPart + 1; n <= 14<<20/playPart; n++ {
					if got := f.calls(postID(name, n)); got != 1 {
						t.Fatalf("article %d fetched %d times", n, got)
					}
				}
				if f.calls(postID(name, 14<<20/playPart+1)) != 0 {
					t.Fatal("dispatched beyond 8 MiB")
				}
				close(f.release)
				synctest.Wait()
				if c.playNext != 14<<20 {
					t.Errorf("coverage %d, want 14 MiB", c.playNext)
				}
			})
		})
	}
}

func TestReadAheadLeadYieldsToDepth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &roomCache{}
		cache.room.Store(16 << 20)
		e := playEngine(t, newFakeFetcher(), cache)
		a, c := coveredSource(e)
		b, d := coveredSource(e)
		base := c.playNext
		check := func(want int64) {
			t.Helper()
			_, _, end, _ := a.playTarget()
			if end != base+want {
				t.Errorf("extension %d, want %d", end-base, want)
			}
		}
		c.playNext += 4 << 20
		check(10 << 20)
		d.playNext = d.next
		check(0)
		b.playLead.Store(0)
		check(0)
		c.playNext = c.next
		check(0)
		if got, _, to, _ := b.playTarget(); got == nil || to != base {
			t.Fatal("ordinary work blocked")
		}
		c.playNext = base
		for _, reason := range []string{"paused", "idle", "closed", "below low water", "gap", "caught up"} {
			b.playPaused.Store(reason == "paused")
			d.used = time.Now()
			b.closed = reason == "closed"
			d.playNext = d.next
			b.plan.rarGap = reason == "gap"
			switch reason {
			case "idle":
				d.used = d.used.Add(-playIdle)
			case "below low water":
				d.playNext = base - playLowWater + 1
			case "gap":
				b.plan.lay = &layout{ext: []extent{{inner: d.next, size: 1 << 20}, {}}}
			case "caught up":
				d.playNext = base
			}
			check(16 << 20)
		}
	})
}

func TestReadAheadLeadResumesAfterPeerFill(t *testing.T) {
	for _, mode := range []string{"batch", "rolling"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeFetcher()
				cache := &roomCache{}
				cache.room.Store(16 << 20)
				e := playEngine(t, f, cache)
				if mode == "rolling" {
					e = rollingEngine(t, f, cache)
				}
				a := goalSource(t, f, e, "resume.mkv")
				synctest.Wait()
				c := goalCursor(t, a)
				c.playNext = c.next + a.playAheadBytes()
				base := c.playNext
				a.playLead.Store(14 << 20)
				b, d := coveredSource(e)
				b.playLead.Store(0)
				d.playNext = 0
				a.kickPlayAhead()
				synctest.Wait()
				a.mu.Lock()
				if c.playNext != base {
					t.Errorf("extended before peer fill: %d", c.playNext)
				}
				a.mu.Unlock()
				b.mu.Lock()
				d.playNext = d.next + b.playAheadBytes()
				b.mu.Unlock()
				time.Sleep(playReplan)
				synctest.Wait()
				if c.playNext != c.next+14<<20 {
					t.Fatal("did not resume")
				}
			})
		})
	}
}
