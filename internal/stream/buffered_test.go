package stream

import (
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
)

// indexedMemCache is a cache tests can evict single slots from, and which
// refuses the slots in refuse.
type indexedMemCache struct {
	memSegmentCache
	refuse  []int
	busy    chan struct{} // the index answers once it is closed
	waiting atomic.Int32
	shared  bool // between servers: its index says nothing
}

func (c *indexedMemCache) IndexTells() bool { return !c.shared }

func (c *indexedMemCache) Put(id string, seg int, b []byte) error {
	if slices.Contains(c.refuse, seg) {
		return core.ErrBudgetExhausted
	}
	return c.memSegmentCache.Put(id, seg, b)
}

func (c *indexedMemCache) IndexedSegmentSize(id string, seg int) (int64, bool) {
	if c.busy != nil {
		c.waiting.Add(1)
		<-c.busy
	}
	b, ok := c.Get(id, seg)
	return int64(len(b)), ok
}

func (c *indexedMemCache) Has(id string, seg int) bool {
	_, ok := c.Get(id, seg)
	return ok
}

func (c *indexedMemCache) evict(id string, segs ...int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, seg := range segs {
		delete(c.segs, c.key(id, seg))
	}
}

const bufferedPart = 10_000

// bufferedSource opens a film of 40 articles and stores the given ones.
func bufferedSource(t *testing.T, cache *indexedMemCache, stored ...[2]int) *source {
	t.Helper()
	f := newFakeFetcher()
	doc := post(t, f, bufferedPart, postFile{name: "film.mkv", data: mkvBytes(5, 40*bufferedPart)})
	e := newTestEngine(t, f, cache, Options{})
	src := openSource(t, e, "film", doc).(*source)
	waitPersisted(e)
	cache.evict("film", 0) // from the open
	for _, r := range stored {
		if err := e.Prefetch(t.Context(), "film", doc, int64(r[0])*bufferedPart, int64(r[1]-r[0])*bufferedPart); err != nil {
			t.Fatal(err)
		}
	}
	waitPersisted(e)
	return src
}

func wantKept(t *testing.T, src *source, from, want int64) {
	t.Helper()
	if n, ok := src.keptFrom(from); n != want || !ok {
		t.Errorf("from %d: %d kept, %v; want %d", from, n, ok, want)
	}
}

// Two viewers of one source. The read-ahead of the second passed article 33,
// whose write the cache refused, and the first lost article 12 since. Each
// viewer has what is left ahead of its own playhead, whoever read last.
func TestBufferedFromIsEachViewersOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const p = bufferedPart
		cache := &indexedMemCache{refuse: []int{33}}
		src := bufferedSource(t, cache, [2]int{10, 15}, [2]int{31, 36})
		want := func(viewer string, from, n int64, known bool) {
			t.Helper()
			if got, ok := src.BufferedFrom(viewer, from); got != n || ok != known {
				t.Errorf("%s from %d: %d, %v; want %d, %v", viewer, from, got, ok, n, known)
			}
			synctest.Wait() // for the check it started
		}
		want("a", 10*p, 0, false) // has not read here
		src.sessions.of("a")
		src.sessions.of("b")
		want("a", 10*p, 0, false) // the first check is on its way
		want("b", 31*p, 0, false)
		want("a", 10*p, 5*p, true)
		want("b", 31*p, 2*p, true)

		cache.evict("film", 12)
		want("a", 11*p, 4*p, true) // from the last check
		time.Sleep(keptFresh)
		want("a", 11*p, 4*p, true) // starts the next one
		want("a", 11*p, p, true)
		want("a", 13*p, 0, true) // past what was kept
		want("a", 2*p, 0, false) // back
		want("a", 2*p, 0, true)
		time.Sleep(keptStands)
		want("a", 2*p, 0, false) // too long ago
	})
}

// While the cache's index is busy the question is answered all the same.
func TestBufferedFromDoesNotWaitForTheCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const p = bufferedPart
		cache := &indexedMemCache{}
		src := bufferedSource(t, cache, [2]int{10, 15})
		src.sessions.of("a")
		src.BufferedFrom("a", 10*p)
		synctest.Wait()
		time.Sleep(keptFresh)
		cache.busy = make(chan struct{})
		for range 3 {
			if n, ok := src.BufferedFrom("a", 11*p); n != 4*p || !ok {
				t.Fatalf("%d, %v", n, ok)
			}
			synctest.Wait()
		}
		if n := cache.waiting.Load(); n != 1 {
			t.Errorf("%d checks at once", n)
		}
		close(cache.busy)
	})
}

// A repair stores its span once, and references to it in the following slots.
// Without the span they serve nothing.
func TestBufferedFromNeedsTheSpanOfAReference(t *testing.T) {
	const p = bufferedPart
	cache := &indexedMemCache{}
	src := bufferedSource(t, cache, [2]int{0, 20})
	pf := src.rel.files[0]
	cache.evict("film", 5, 6, 7)
	src.e.persistRepair(src.rel, "film", pf, 5, 7, &segData{
		begin: 5 * p, data: make([]byte, 3*p), fileSize: 40 * p, total: 40, name: "film.mkv", rangeExact: true, repairedSpan: true,
	})
	src.e.wg.Wait()
	check := func(what string, from, ready int64) {
		t.Helper()
		wantKept(t, src, from*p, ready*p)
		// The figure ends at the first article a read would not find.
		_, ok := src.e.cachedSegment(t.Context(), "film", pf.cacheSlot(int(from)), pf, int(from))
		if ok != (ready > 0) {
			t.Errorf("%s: a read finds article %d: %v, but %d are ready", what, from, ok, ready)
		}
	}
	check("whole span", 0, 20)
	check("whole span", 6, 14)
	check("whole span", 7, 13)
	span, _ := cache.Get("film", 5)
	cache.evict("film", 5)
	check("span evicted", 0, 5)
	check("span evicted", 6, 0)
	check("span evicted", 7, 0)
	check("span evicted", 8, 12)
	plain := &segData{begin: 5 * p, data: make([]byte, p), fileSize: 40 * p, total: 40, name: "film.mkv", rangeExact: true}
	if err := src.e.putSegment("film", 5, plain); err != nil {
		t.Fatal(err)
	}
	check("the article alone is back", 5, 1)
	check("the article alone is back", 6, 0)
	if err := cache.Put("film", 5, span); err != nil {
		t.Fatal(err)
	}
	check("the span is back", 5, 15)
}

// The read-ahead does not fetch what another listing of the same post holds,
// so for this one it is no hole.
func TestBufferedFromFollowsAnotherListing(t *testing.T) {
	const p = bufferedPart
	f := newFakeFetcher()
	film := postFile{name: "film.mkv", data: mkvBytes(5, 40*p)}
	nfo := postFile{name: "film.nfo", data: randBytes(6, 3*p)}
	first, second := post(t, f, p, film, nfo), post(t, f, p, nfo, film)
	cache := &indexedMemCache{}
	e := sharedTestEngine(t, f, cache, Options{})
	a := openSource(t, e, "one", first).(*source)
	if err := e.Prefetch(t.Context(), "one", first, 0, 40*p); err != nil {
		t.Fatal(err)
	}
	waitPersisted(e)
	src := openSource(t, e, "two", second).(*source)
	waitPersisted(e)
	before := f.totalCalls()
	if err := e.Prefetch(t.Context(), "two", second, 10*p, 20*p); err != nil {
		t.Fatal(err)
	}
	if n := f.totalCalls() - before; n != 0 || cache.Has("two", src.plan.vols[0].cacheSlot(15)) {
		t.Fatalf("the read-ahead fetched %d articles the other listing holds", n)
	}
	wantKept(t, src, 10*p, 30*p)

	other := a.plan.vols[0]
	cache.evict("one", other.cacheSlot(20))
	wantKept(t, src, 10*p, 10*p)
	// A reference of the other listing is no use to this one.
	if err := cache.Put("one", other.cacheSlot(20), encodeSpanRef(other.cacheSlot(19), &segData{data: make([]byte, 2*p)})); err != nil {
		t.Fatal(err)
	}
	wantKept(t, src, 10*p, 10*p)
}

func TestBufferedFromStopsWhereTheLayoutDoes(t *testing.T) {
	const p = bufferedPart
	for _, tc := range []struct {
		name  string
		spoil func(*source)
		from  int64
		ready int64 // -1: the source cannot tell
	}{
		{"end of the film", func(*source) {}, 30 * p, 10 * p},
		{"past the end", func(*source) {}, 41 * p, 0},
		{"an unresolved archive middle", func(s *source) {
			s.plan.rarGap = true
			s.plan.lay = &layout{size: 40 * p, ext: []extent{{size: 20 * p}, {inner: 20 * p, off: 20 * p, size: 10 * p}, {inner: 30 * p, off: 30 * p, size: 10 * p}}}
		}, 10 * p, 10 * p},
		{"a volume not verified", func(s *source) { s.plan.verified = []bool{false} }, 10 * p, 0},
		{"encrypted", func(s *source) { s.plan.encrypted = &archive.Member{} }, 10 * p, -1},
		{"no layout", func(s *source) { s.plan.lay = nil }, 10 * p, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := bufferedSource(t, &indexedMemCache{}, [2]int{0, 40})
			src.plan.mu.Lock()
			tc.spoil(src)
			src.plan.mu.Unlock()
			if tc.ready >= 0 {
				wantKept(t, src, tc.from, tc.ready)
			} else if n, ok := src.keptFrom(tc.from); ok {
				t.Errorf("%d kept; want no answer", n)
			}
		})
	}
}

// A cache shared between servers can't tell from its index alone what is stored.
// That is no answer, and not an empty buffer.
func TestBufferedFromSaysNothingForASharedCache(t *testing.T) {
	cache := &indexedMemCache{}
	src := bufferedSource(t, cache, [2]int{0, 20})
	if n, ok := src.keptFrom(0); !ok || n == 0 {
		t.Fatalf("a cache of its own: %d, %v", n, ok)
	}
	cache.shared = true
	if n, ok := src.keptFrom(0); ok {
		t.Fatalf("a shared cache: %d kept", n)
	}
}
