package catalog

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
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
