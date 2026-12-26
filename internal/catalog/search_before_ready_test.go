package catalog

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
)

// After an update searches take the way of the release before until the stored
// search is complete. A viewer who has watched a sequel must not find it before
// the film they typed in that time, and nobody may see the order change after.
func TestWatchedSequelStaysBehindTheTypedFilmUntilTheStoredSearchIsReady(t *testing.T) {
	c, ctx := matrixSearchCatalog(t)
	for _, key := range []core.RatingKey{core.MovieKey(2), core.MovieKey(3), core.MovieKey(4), core.MovieKey(5)} {
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET collection_id=2344,collection_name='The Matrix Collection' WHERE key=?`, int64(key)); err != nil {
			t.Fatal(err)
		}
	}
	c.searchIx.ix.Store(nil)
	waitSearchIndex(t, c, ctx)
	c.RunPostgresStoredLexicon(ctx)

	reloaded := core.MovieKey(3)
	for _, level := range []int{0, core.AffinityServer, core.AffinityViewer} {
		viewer := core.WithSearchAffinity(core.WithExplicitSearch(core.WithLocalResponse(ctx)),
			func(context.Context, []core.RatingKey) map[core.RatingKey]int {
				return map[core.RatingKey]int{reloaded: level}
			})
		for _, query := range []string{"matrix", "the matrix"} {
			types := []core.MediaType{core.TypeMovie, core.TypeShow}
			before, err := c.Search(viewer, query, types, 10)
			if err != nil {
				t.Fatal(err)
			}
			after, _, err := c.StoredRootSearchPage(viewer, query, types, []core.Filter{{Type: core.TypeMovie}, {Type: core.TypeShow}},
				core.SearchPageOrder{}, 0, 10, nil, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			names := func(titles []core.Title) (out []string) {
				for _, title := range titles {
					out = append(out, title.Title)
				}
				return out
			}
			if len(before) == 0 || before[0].Key != core.MovieKey(2) {
				t.Errorf("Reloaded known at level %d: %q before the stored search = %v, want The Matrix first", level, query, names(before))
			}
			if got, want := names(before), names(after.Items); !slices.Equal(got, want) {
				t.Errorf("Reloaded known at level %d: %q before the stored search = %v, after = %v", level, query, got, want)
			}
		}
	}
}

// While an upgrade fills the stored search the title index in memory ranks the
// searches. It is built before anybody searches, and its memory is given back
// once the stored search answers.
func TestTitleIndexIsBuiltWhileTheStoredSearchIsNotReadyAndGivenBackAfter(t *testing.T) {
	if hoststat.SmallMemoryHost() {
		t.Skip("a small host leaves the index to the first search")
	}
	c, ctx := matrixSearchCatalog(t)
	c.RunPostgresStoredLexicon(ctx)
	c.searchIx.ix.Store(nil)
	idle := func() {
		if done := c.BackgroundIdle(); done != nil {
			<-done
		}
	}
	setPending := func(pending int) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_search_lexicon_progress SET pending=? WHERE id=1`, pending); err != nil {
			t.Fatal(err)
		}
		c.storedSearchReady.Store(false)
	}
	setPending(1)
	c.WarmTitleIndex(ctx)
	idle()
	if c.searchIx.ix.Load() == nil {
		t.Fatal("no title index while the stored search is not ready")
	}
	setPending(0)
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatalf("stored search ready = %t, %v", ready, err)
	}
	if c.searchIx.ix.Load() != nil {
		t.Error("the title index stays in memory although the stored search answers")
	}
	c.WarmTitleIndex(ctx)
	idle()
	if c.searchIx.ix.Load() != nil {
		t.Error("a server with a complete stored search builds the title index at the start")
	}
}

// A build on a large library takes seconds. A search in the middle of it must
// not wait for it once more: the literal match answers.
func TestSearchDoesNotWaitAgainForATitleIndexThatTakesLong(t *testing.T) {
	c, ctx := matrixSearchCatalog(t)
	never := make(chan struct{})
	c.searchIx.ix.Store(nil)
	c.searchIx.mu.Lock()
	c.searchIx.building, c.searchIx.begun = never, time.Now()
	c.searchIx.mu.Unlock()
	if c.searchIndexSlow() {
		t.Fatal("a build that has just begun already counts as slow")
	}
	c.searchIx.mu.Lock()
	c.searchIx.begun = time.Now().Add(-searchIndexFirstWait)
	c.searchIx.mu.Unlock()
	if !c.searchIndexSlow() {
		t.Fatal("a build that has taken longer than a search waits is still waited for")
	}
	titles, err := c.Search(core.WithExplicitSearch(core.WithLocalResponse(ctx)), "matrix", nil, 10)
	if err != nil || len(titles) == 0 || titles[0].Key != core.MovieKey(2) {
		t.Fatalf("search during the build = %v, %v, want The Matrix first", titles, err)
	}
	c.searchIx.mu.Lock()
	c.searchIx.building = nil
	c.searchIx.mu.Unlock()
}
