package playback

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

const reservePart = 128 << 10

type reservePosting struct {
	core.ArticleFetcher
	name  string
	data  []byte
	mu    sync.Mutex
	calls map[string]int
	stall chan struct{}
}

func (f *reservePosting) nzb() []byte {
	total := (len(f.data) + reservePart - 1) / reservePart
	file := nntptest.PostedFile{Name: f.name, Subject: fmt.Sprintf(`"%s" yEnc (1/%d)`, f.name, total)}
	for off := 0; off < len(f.data); off += reservePart {
		n := off/reservePart + 1
		file.Segments = append(file.Segments, nntptest.PostedSegment{
			Number: n, MessageID: fmt.Sprintf("%d@test", n), Bytes: min(reservePart, len(f.data)-off) + 400,
		})
	}
	return nntptest.BuildNZB([]nntptest.PostedFile{file}, nntptest.PostOptions{})
}

func (f *reservePosting) BodyPart(ctx context.Context, id string, _ []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	var n int
	if _, err := fmt.Sscanf(id, "%d@test", &n); err != nil {
		return nil, core.ArticlePart{}, err
	}
	f.mu.Lock()
	f.calls[id]++
	f.mu.Unlock()
	if f.stall != nil && prio == core.PriorityPrefetch {
		select {
		case <-f.stall:
		case <-ctx.Done():
			return nil, core.ArticlePart{}, ctx.Err()
		}
	}
	lo, hi := (n-1)*reservePart, min(n*reservePart, len(f.data))
	return bytes.Clone(f.data[lo:hi]), core.ArticlePart{
		Name: f.name, FileSize: int64(len(f.data)), Part: n, Total: (len(f.data) + reservePart - 1) / reservePart,
		Begin: int64(lo + 1), End: int64(hi),
	}, nil
}

type prefixCache struct {
	*fakeCache
	parts sync.Map
	limit int64
}

func (c *prefixCache) Get(_ string, i int) ([]byte, bool) {
	v, ok := c.parts.Load(i)
	if !ok {
		return nil, false
	}
	return bytes.Clone(v.([]byte)), true
}

func (c *prefixCache) Put(_ string, i int, b []byte) error {
	c.parts.Store(i, bytes.Clone(b))
	return nil
}

func (c *prefixCache) UsageLimit() int64 { return c.limit }

func (c *prefixCache) Has(_ string, i int) bool { _, ok := c.parts.Load(i); return ok }

// The engine takes over the reserve only when it has a playing reader.
// The cached read must succeed without admitting the generation to Usenet.
func TestDirectPlayCachedPrefix(t *testing.T) {
	for _, kind := range []string{"plain", "rar"} {
		for _, mode := range []string{"batch", "rolling"} {
			for _, scenario := range []string{
				"open", "seek", "cached", "paused", "idle", "cold", "zero cap", "handover", "between reports", "drain", "encoder leaves",
			} {
				t.Run(kind+"/"+mode+"/"+scenario, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) { checkReservePrefix(t, kind, mode, scenario) })
				})
			}
		}
	}
}

func checkReservePrefix(t *testing.T, kind, mode, scenario string) {
	const duration = 256 * time.Second
	const size = 4 << 20
	f := &reservePosting{name: "movie.mkv", data: decoyMKV(duration, size), calls: make(map[string]int)}
	if kind == "rar" {
		vols, err := archivetest.BuildRAR([]archivetest.RARFile{{Name: f.name, Data: f.data}}, archivetest.RAROptions{Version: 5})
		if err != nil {
			t.Fatal(err)
		}
		f.name, f.data = "movie.rar", vols[0]
	}
	doc := f.nzb()
	cache := &prefixCache{fakeCache: newFakeCache(), limit: -1}
	if scenario == "zero cap" {
		cache.limit = 0
	}
	opts := stream.Options{
		PlaybackReadAhead: 5 * time.Minute, ReadAheadMin: reservePart, ReadAheadMax: reservePart, PrefetchParallel: 1,
	}
	if mode == "rolling" {
		opts.ReadAheadParallel = 16
	}
	e := stream.New(f, cache, opts, nil)
	defer e.Close()
	src, err := e.Open(t.Context(), "movie", doc)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	src.(core.PlaybackDurationSetter).SetPlaybackDuration(duration)
	tm := TimeMap{Size: size, Duration: duration}
	var pos time.Duration
	if scenario == "seek" {
		pos = 96 * time.Second
	}
	off := tm.OffsetAt(pos)
	edge := off + 1<<20
	if scenario == "cached" {
		edge = size
	}
	if scenario == "cold" || scenario == "zero cap" {
		edge = 0
	}
	if err := e.Prefetch(t.Context(), "movie", doc, 0, edge); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	clear(f.calls)
	s := newSession("play", identity{key: movieKey}, owner, defaultCaps("player"), &core.Title{}, "", time.Now())
	defer s.stopCancel()
	defer s.sources.seal()
	g := &generation{
		ctx: t.Context(), sess: s, src: src, tmap: tm, info: core.MediaInfo{Size: size, Duration: duration},
		res: &core.Resolution{Release: core.Release{ID: "movie", Protocol: core.ProtocolUsenet}, NZB: doc},
	}
	s.cur, s.decision, s.viewerState = g, core.DecisionDirectPlay, "playing"
	s.lastProgressAt = time.Now()
	m := &Manager{
		now: time.Now, log: slog.New(slog.DiscardHandler), deps: Deps{Cache: cache, Engine: e},
		sessions: map[string]*session{s.id: s},
	}
	read := func(at int64) {
		t.Helper()
		ctx := m.withUsenetRead(t.Context(), g)
		if _, err := src.(core.ContextReaderAt).ReadAtContext(ctx, make([]byte, 4096), at); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
	}
	if scenario == "cold" || scenario == "zero cap" {
		// An uncached read admits the generation. The next read creates
		// the cursor before the first playing report.
		read(2 * reservePart)
		if !g.usesUsenet() {
			t.Fatal("cold read did not claim a slot")
		}
		read(2*reservePart + 4096)
		pos = 16 * time.Second
		m.maintainReserve(s, pos, "playing")
		synctest.Wait()
		if scenario == "zero cap" {
			// Beta can request the reserve even if retention is limited.
			if s.reserve.generation != g || !cache.Has("movie", 13) || cache.Has("movie", 24) {
				t.Fatal("zero cap did not leave the reserve alone to fill")
			}
			return
		}
		if s.reserve.generation != nil || !cache.Has("movie", 24) {
			t.Fatal("cold reader did not fill alone")
		}
		return
	}
	if scenario == "seek" {
		read(0)
	}
	read(off)
	if len(f.calls) != 0 || g.usesUsenet() {
		t.Fatal("opening read missed the cache")
	}
	switch scenario {
	case "handover", "between reports", "drain", "encoder leaves":
		f.stall = make(chan struct{})
		defer s.reserve.stop()
	case "paused":
		s.viewerState = "paused"
	case "idle":
		time.Sleep(time.Hour)
	}
	if (scenario != "idle" && scenario != "paused") != m.sessionCountsForLimit(s, time.Now()) {
		t.Fatal("wrong session liveness")
	}
	if scenario == "encoder leaves" {
		// Hold a reserve article while the encoder vetoes the lead. The
		// next report can publish a lead, but still has no reader.
		encoder := &session{id: "encoder", decision: core.DecisionRemux, cur: &generation{src: src}}
		m.sessions[encoder.id] = encoder
		m.maintainReserve(s, pos, s.viewerState)
		synctest.Wait()
		if !s.reserve.running || len(f.calls) == 0 {
			t.Fatal("vetoed reserve did not start")
		}
		delete(m.sessions, encoder.id)
	}
	m.maintainReserve(s, pos, s.viewerState)
	synctest.Wait()
	if g.usesUsenet() {
		t.Fatal("reserve charged a viewer slot")
	}
	if f.stall != nil {
		firstMissing := 0
		for cache.Has("movie", firstMissing) {
			firstMissing++
		}
		if len(f.calls) == 0 || !s.reserve.running {
			t.Fatal("reserve did not start")
		}
		// A miss elsewhere admits the generation without consuming the
		// stalled article. Read the playhead again with the lead in place.
		read(3 << 20)
		// A second reader can start between progress reports. Its lead
		// must retire the old range before the next article is started.
		if scenario != "handover" {
			read(3<<20 + 4096)
			read(3<<20 + 128<<10)
			read(3<<20 + 256<<10)
			if scenario == "drain" {
				m.maintainReserve(s, 208*time.Second, "playing")
				synctest.Wait()
			}
			close(f.stall)
			synctest.Wait()
			if scenario == "drain" && !cache.Has("movie", firstMissing) {
				t.Fatal("handover discarded the outstanding article")
			}
			if s.reserve.running || cache.Has("movie", 11) || !cache.Has("movie", 30) {
				t.Fatal("reserve kept filling behind the new reader")
			}
			return
		}
		joined := e.Stats().Coalesced
		read(4096)
		if e.Stats().Coalesced == joined {
			t.Fatal("engine did not join the stalled reserve fetch")
		}
		m.maintainReserve(s, pos, "playing")
		synctest.Wait()
		if s.reserve.generation != nil || s.reserve.running {
			t.Fatal("reader did not take over")
		}
		close(f.stall)
		synctest.Wait()
		if !cache.Has("movie", 24) {
			t.Fatal("engine did not continue past the reserve")
		}
		for id, n := range f.calls {
			if n > 1 {
				t.Errorf("article %s fetched %d times", id, n)
			}
		}
	} else if scenario == "open" || scenario == "seek" {
		// Each article spans eight seconds. The normal 90 s reserve
		// with four seconds of slack ends in the twelfth article.
		last := int(off/reservePart) + 11
		if len(f.calls) == 0 || !cache.Has("movie", last) || cache.Has("movie", last+1) {
			t.Fatalf("want the reserve across the cache edge through segment %d, fetched %v", last, f.calls)
		}
	} else if len(f.calls) != 0 {
		t.Fatalf("unexpected provider fetches: %v", f.calls)
	}
}
