package debrid

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// gatherInner streams its answer in batches and returns final, as an
// indexer fleet that de-duplicates after streaming does; it can report a
// missing indexer, share another search's indexer request (follower, marked
// as the indexer flight marks it), take slow, answer controlled searches
// and rescue.
type gatherInner struct {
	fakeInner
	batches    [][]core.Release
	final      []core.Release
	incomplete bool
	follower   bool
	slow       time.Duration
	pending    bool
	polled     chan core.IndexerSearchResult
}

func (g *gatherInner) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	for _, b := range g.batches {
		if arrived != nil {
			arrived(slices.Clone(b))
		}
	}
	time.Sleep(g.slow)
	if g.incomplete {
		core.NoteSearchIncomplete(ctx)
	}
	if g.follower {
		core.NoteSearchIncomplete(ctx)
		core.SearchGatherFrom(ctx).MarkIncomplete()
	}
	return slices.Clone(g.final), nil
}

func (g *gatherInner) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return g.SearchWith(ctx, req, nil)
}

func (g *gatherInner) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return g.SearchWith(ctx, req, nil)
}

func (g *gatherInner) SearchWithOptions(ctx context.Context, req core.SearchRequest, opts core.IndexerSearchOptions) (core.IndexerSearchResult, error) {
	rels, _ := g.SearchWith(ctx, req, nil)
	res := core.IndexerSearchResult{Releases: rels}
	if g.pending {
		res.Pending = []core.IndexerRef{{IndexerID: "slow"}}
	}
	if opts.ContinueSearch != nil {
		opts.ContinueSearch(func(context.Context) core.IndexerSearchResult {
			return core.IndexerSearchResult{Releases: slices.Clone(g.final)}
		})
	}
	return res, nil
}

func newFinishHarness(t *testing.T) (*harness, *fakeSearchHinter) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	hinter := searchOnlyHinter()
	h.svc.SetCacheHinter(hinter)
	return h, hinter
}

var finishReq = core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 2001, IDs: core.IDs{TMDB: 7}}

// A standalone search asks once, when it completes, about its final
// answer: its streaming arrivals never ask.
func TestSearchFinishAsksOnceAtCompletion(t *testing.T) {
	h, hinter := newFinishHarness(t)
	inner := &gatherInner{
		batches: [][]core.Release{{hintRelease("r1", 1)}, {hintRelease("r2", 2)}},
		final:   []core.Release{hintRelease("r1", 1), hintRelease("r2", 2), hintRelease("r3", 3)},
	}
	var arrivals int
	if _, err := NewIndexer(inner, h.svc).SearchWith(purposeCtx(t), finishReq, func([]core.Release) { arrivals++ }); err != nil {
		t.Fatal(err)
	}
	calls := hinter.searchCalls()
	if arrivals != 2 || len(calls) != 1 {
		t.Fatalf("%d arrivals, %d asks; want 2 arrivals and one ask", arrivals, len(calls))
	}
	if got := askedHashes(calls[0]); !slices.Equal(got, []string{hintHash(1), hintHash(2), hintHash(3)}) {
		t.Fatalf("asked %v", got)
	}
	if hinter.keys[0] == "" || !strings.Contains(hinter.keys[0], "movie") {
		t.Fatalf("title key %q", hinter.keys[0])
	}
}

// A query inside an enclosing search's gather only adds to it. A search
// that ran to its end asks about what it received even when an indexer did
// not answer; one that took another search's shared answer asks nothing.
func TestSearchFinishOwnerAndCompleteness(t *testing.T) {
	h, hinter := newFinishHarness(t)
	inner := &gatherInner{final: []core.Release{hintRelease("r1", 1)}}
	idx := NewIndexer(inner, h.svc)
	ctx, _, _ := core.WithSearchGather(purposeCtx(t))
	if _, err := idx.Search(ctx, finishReq); err != nil {
		t.Fatal(err)
	}
	if n := len(hinter.searchCalls()); n != 0 {
		t.Fatalf("an inner query asked %d times", n)
	}
	inner.incomplete = true
	ctx, coverage := core.WithSearchCoverage(purposeCtx(t))
	if _, err := idx.Search(ctx, finishReq); err != nil {
		t.Fatal(err)
	}
	if n := len(hinter.searchCalls()); n != 1 || !coverage.Incomplete() {
		t.Fatalf("a search missing an indexer asked %d times (coverage incomplete %v), want once", n, coverage.Incomplete())
	}
	inner.incomplete, inner.follower = false, true
	if _, err := idx.Search(purposeCtx(t), finishReq); err != nil {
		t.Fatal(err)
	}
	if n := len(hinter.searchCalls()); n != 1 {
		t.Fatalf("a search on a shared indexer answer asked (%d asks in all)", n)
	}
}

// A search slower than the early cache-check window leaves its coverage
// incomplete, so it is not cached as the fleet's answer, but it ran to its
// end and asks once about what it received.
func TestSearchFinishAsksAfterCacheCheckWindow(t *testing.T) {
	h, hinter := newFinishHarness(t)
	h.svc.db = nil
	inner := &gatherInner{final: []core.Release{hintRelease("r1", 1)}, slow: 9 * time.Second}
	idx := NewIndexer(inner, h.svc)
	synctest.Test(t, func(t *testing.T) {
		ctx, coverage := core.WithSearchCoverage(purposeCtx(t))
		if _, err := idx.SearchWith(ctx, finishReq, func([]core.Release) {}); err != nil {
			t.Fatal(err)
		}
		if !coverage.Incomplete() {
			t.Fatal("the expired cache-check window left the search complete")
		}
		if n := len(hinter.searchCalls()); n != 1 {
			t.Fatalf("asked %d times after the window expired, want once", n)
		}
	})
}

// A completed controlled search asks once; a bounded one (early return or
// pending indexers) and its continuation polls never ask. Rescue asks as
// it completes.
func TestSearchFinishControlledAndRescue(t *testing.T) {
	h, hinter := newFinishHarness(t)
	inner := &gatherInner{final: []core.Release{hintRelease("r1", 1)}}
	idx := NewIndexer(inner, h.svc)
	var polls int
	opts := core.IndexerSearchOptions{FirstResults: true, ContinueSearch: func(snapshot func(context.Context) core.IndexerSearchResult) {
		snapshot(purposeCtx(t))
		polls++
	}}
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, opts); err != nil {
		t.Fatal(err)
	}
	inner.pending = true
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, core.IndexerSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(hinter.searchCalls()); n != 0 || polls != 1 {
		t.Fatalf("bounded searches and polls asked %d times (%d polls)", n, polls)
	}
	inner.pending = false
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, core.IndexerSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(hinter.searchCalls()); n != 1 {
		t.Fatalf("a completed controlled search asked %d times, want 1", n)
	}
	if _, err := idx.SearchRescue(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeRescue), finishReq); err != nil {
		t.Fatal(err)
	}
	if n := len(hinter.searchCalls()); n != 2 {
		t.Fatalf("rescue asked %d times in all, want 2", n)
	}
}

// An indexer without controlled fan-out answers SearchWithOptions with a
// plain search: a bounded request still asks nothing, an unbounded one asks
// once.
func TestSearchFinishPlainFallbackKeepsBounds(t *testing.T) {
	h, hinter := newFinishHarness(t)
	idx := NewIndexer(&fakeInner{results: []core.Release{hintRelease("r1", 1)}}, h.svc)
	for _, opts := range []core.IndexerSearchOptions{{FirstResults: true}, {MinResults: 1}, {WaitTimeout: time.Second}} {
		if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, opts); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(hinter.searchCalls()); n != 0 {
		t.Fatalf("bounded plain searches asked %d times", n)
	}
	if _, err := idx.SearchWithOptions(purposeCtx(t), finishReq, core.IndexerSearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(hinter.searchCalls()); n != 1 {
		t.Fatalf("an unbounded plain search asked %d times, want once", n)
	}
}

// Playback, detail, console and rescue searches ask; warm-up and
// availability searches only with a quota-bearing background budget, not
// with none, a nil one or a hook that approves everything; feed polls,
// caps, tests and untagged searches never do.
func TestSearchFinishPurposes(t *testing.T) {
	approve := func(context.Context, string, string, int64) error { return nil }
	budgets := map[string]func(context.Context) context.Context{
		"none":    func(ctx context.Context) context.Context { return ctx },
		"quota":   func(ctx context.Context) context.Context { return core.WithQuotaBudget(ctx, approve) },
		"approve": func(ctx context.Context) context.Context { return core.WithBackgroundBudget(ctx, approve) },
		"nil":     func(ctx context.Context) context.Context { return core.WithQuotaBudget(ctx, nil) },
	}
	for _, tc := range []struct {
		purpose string
		budget  string
		ask     bool
	}{
		{core.IndexerPurposePlayback, "none", true},
		{core.IndexerPurposeDetail, "none", true},
		{core.IndexerPurposeConsole, "none", true},
		{core.IndexerPurposeRescue, "none", true},
		{core.IndexerPurposeWarmup, "none", false},
		{core.IndexerPurposeWarmup, "approve", false},
		{core.IndexerPurposeWarmup, "nil", false},
		{core.IndexerPurposeWarmup, "quota", true},
		{core.IndexerPurposeAvailability, "none", false},
		{core.IndexerPurposeAvailability, "approve", false},
		{core.IndexerPurposeAvailability, "quota", true},
		{core.IndexerPurposeFeed, "quota", false},
		{core.IndexerPurposeCaps, "none", false},
		{core.IndexerPurposeTest, "none", false},
		{core.IndexerPurposeOther, "none", false},
	} {
		h, hinter := newFinishHarness(t)
		ctx := core.WithIndexerPurpose(t.Context(), tc.purpose)
		if tc.purpose == core.IndexerPurposeOther {
			ctx = t.Context()
		}
		ctx = budgets[tc.budget](ctx)
		if _, err := NewIndexer(&gatherInner{final: []core.Release{hintRelease("r1", 1)}}, h.svc).Search(ctx, finishReq); err != nil {
			t.Fatal(err)
		}
		if asked := len(hinter.searchCalls()) > 0; asked != tc.ask {
			t.Errorf("%s (budget %s): asked %v, want %v", tc.purpose, tc.budget, asked, tc.ask)
		}
	}
}

// The search waits for the answer, within the caller's time, and ranks
// with it: a torrent hinted cached moves ahead. A caller with less time
// than the ask's 2 s is not held past its own deadline.
func TestSearchFinishWaitsWithinCallerTime(t *testing.T) {
	h, hinter := newFinishHarness(t)
	hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, found func(map[string][]string)) {
		select {
		case <-time.After(100 * time.Millisecond):
			found(map[string][]string{hintHash(2): {config.DebridRealDebrid}})
		case <-ctx.Done():
		}
	}
	inner := &gatherInner{final: []core.Release{hintRelease("r1", 1), hintRelease("r2", 2)}}
	got, err := NewIndexer(inner, h.svc).Search(purposeCtx(t), finishReq)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "r2" {
		var ids []string
		for _, r := range got {
			ids = append(ids, r.ID)
		}
		t.Fatalf("ranked %v, want the hinted torrent first", ids)
	}
	hinter.searchAnswer = func(ctx context.Context, _ []CacheHintCandidate, _ func(map[string][]string)) { <-ctx.Done() }
	ctx, cancel := context.WithTimeout(purposeCtx(t), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := NewIndexer(&gatherInner{final: []core.Release{hintRelease("r3", 3)}}, h.svc).Search(ctx, finishReq); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("search held %v past the caller's 300 ms", took)
	}
}
