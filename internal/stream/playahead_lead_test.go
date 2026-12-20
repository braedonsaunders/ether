package stream

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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
	other := &source{} // a second playing viewer
	for _, tc := range []struct {
		name  string
		lead  int64
		room  int64
		other int64 // the other viewer's lead; -1: not playing
		want  func(from int64) int64
	}{
		{"no lead", 0, 64 << 20, -1, func(int64) int64 { return today }},
		{"room unknown or none keeps the depth", 18 << 20, 0, -1, func(int64) int64 { return today }},
		{"ample room reaches the lead", 18 << 20, 64 << 20, -1, func(int64) int64 { return c.next + 18<<20 }},
		{"short room bounds the extension", 18 << 20, 8 << 20, -1, func(from int64) int64 { return from + 8<<20 }},
		{"room below the depth keeps the depth", 18 << 20, 1 << 20, -1, func(int64) int64 { return today }},
		{"two viewers with leads split the room", 18 << 20, 16 << 20, 1, func(from int64) int64 { return from + 8<<20 }},
		{"a viewer without a lead takes no share", 18 << 20, 16 << 20, 0, func(from int64) int64 { return from + 16<<20 }},
		{"short lead keeps the depth", today - c.next - 1, 64 << 20, -1, func(int64) int64 { return today }},
		{"lead equal to depth", today - c.next, 64 << 20, -1, func(int64) int64 { return today }},
		{"a lead past the end of the file", 100 << 20, 1 << 30, -1, func(int64) int64 { return playSize }},
	} {
		func() {
			src.playLead.Store(tc.lead)
			cache.room.Store(tc.room)
			e.playSources.Delete(other)
			if tc.other >= 0 {
				now := time.Now().UnixNano()
				src.lastRead.Store(now)
				other.lastRead.Store(now)
				other.playLead.Store(tc.other)
				e.playSources.Store(src, struct{}{})
				e.playSources.Store(other, struct{}{})
				defer e.playSources.Delete(src)
				defer e.playSources.Delete(other)
			}
			got, from, to, ok := src.playTarget()
			if !ok || got != c {
				t.Fatalf("target %v for reader %p, want one for %p", ok, got, c)
			}
			if want := tc.want(from); to != want {
				t.Fatalf("%s: target end %d, want %d (from %d, depth end %d)", tc.name, to, want, from, today)
			}
		}()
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
		if _, _, _, ok := src.playTarget(); ok {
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
			src.cursors = append(src.cursors, side)
			time.Sleep(playReplan)
			synctest.Wait()
			if got, _, _, _ := src.playTarget(); got != c || f.canceled.Load() != 0 {
				t.Error("short side read took fill")
			}
		}
		seek := src.cursors[2]
		seek.consumed = playMinConsumed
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
			if _, _, _, ok := src.playTarget(); ok != want {
				t.Fatalf("target %v, want %v", ok, want)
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
