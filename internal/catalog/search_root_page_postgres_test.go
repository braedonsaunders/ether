package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresRestrictedRootSearchKeepsExactTotalsAndRankedPages(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL root search")
	}
	t.Cleanup(c.Close)
	ctx := core.WithSearchLocalOnly(core.WithCatalogViewer(t.Context(), &core.User{ID: 7, MaxContentRating: "PG-13"}))
	if ready, err := c.StoredSearchReady(ctx); err != nil || !ready {
		t.Fatal("the search is not ready")
	}

	const query = "star"
	exact, credit := core.MovieKey(1001), core.MovieKey(1002)
	first, second, denied := core.MovieKey(1003), core.MovieKey(1004), core.MovieKey(1005)
	outsideCredit := core.MovieKey(1006)
	released := c.now().Add(-72 * time.Hour)
	movie := func(key core.RatingKey, title, rating string) core.Title {
		return core.Title{Key: key, Type: core.TypeMovie, Title: title, ContentRating: rating, Released: released}
	}
	firstTitle := movie(first, "Starlight Alpha", "PG")
	firstTitle.OriginalTitle = "Stardust Alpha"
	titles := []core.Title{
		movie(exact, "Star", "PG"), movie(credit, "Northern Skies", "PG"), firstTitle,
		movie(second, "Starlight Beta", "PG"), movie(denied, "Star", "R"), movie(outsideCredit, "Quiet Lake", "PG"),
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []core.RatingKey{exact, credit, denied, outsideCredit} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,kind) VALUES (?,42,'Star','cast')`, key); err != nil {
			t.Fatal(err)
		}
	}
	a, b := core.LocalCatalogueSource(37), core.LocalCatalogueSource(38)
	if _, err := c.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key)
		VALUES (?,?),(?,?),(?,?),(?,?),(?,?),(?,?)`, a, exact, a, first, a, denied, b, first, b, second, b, credit); err != nil {
		t.Fatal(err)
	}
	filters := []core.Filter{
		{Type: core.TypeMovie, CatalogueSources: []string{a}, MaxContentRating: "PG-13"},
		{Type: core.TypeMovie, CatalogueSources: []string{b}, MaxContentRating: "PG-13"},
		{Type: core.TypeSeason, MaxContentRating: "PG-13"},
		{Type: core.TypeEpisode, MaxContentRating: "PG-13", SearchRegularEpisodes: true},
	}
	types := []core.MediaType{core.TypeMovie, core.TypeSeason, core.TypeEpisode}
	leading := func(_ context.Context, named bool, total int) ([]core.Title, error) {
		if !named || total != 4 {
			return nil, fmt.Errorf("leading results saw named=%v and total=%d, want true and 4", named, total)
		}
		return nil, nil
	}
	check := func(t *testing.T) {
		t.Helper()
		for _, tc := range []struct {
			offset, limit int
			keys          []core.RatingKey
		}{
			{offset: 0, limit: 2, keys: []core.RatingKey{exact, credit}},
			{offset: 2, limit: 2, keys: []core.RatingKey{first, second}},
			{offset: 3, limit: 2, keys: []core.RatingKey{second}},
			{offset: 0, limit: 0},
		} {
			page, handled, err := c.StoredRootSearchPage(ctx, query, types, filters, core.SearchPageOrder{}, tc.offset, tc.limit, nil, nil, leading, nil)
			var keys []core.RatingKey
			for _, item := range page.Items {
				keys = append(keys, item.Key)
			}
			if err != nil || !handled || page.Total != 4 || page.ExactTitlePrefix != 1 || !page.Named || !slices.Equal(keys, tc.keys) {
				t.Fatalf("offset %d limit %d: keys=%v total=%d exact=%d named=%v handled=%v err=%v, want %v with total 4 and exact 1",
					tc.offset, tc.limit, keys, page.Total, page.ExactTitlePrefix, page.Named, handled, err, tc.keys)
			}
		}
	}

	t.Run("few titles", check)
	t.Run("relevance without credit matches", func(t *testing.T) {
		page, handled, err := c.StoredRootSearchPage(ctx, "Starlight Alpha", types, filters, core.SearchPageOrder{}, 0, 1, nil, nil, nil, nil)
		if err != nil || !handled || len(page.Items) != 1 || page.Items[0].Key != first || page.Items[0].Title != firstTitle.Title {
			t.Fatalf("items=%+v handled=%v err=%v, want hydrated title %q", page.Items, handled, err, firstTitle.Title)
		}
	})

	// More than a complete range of higher-ranked titles lack a grant.
	// They must consume neither the title page nor the exact total.
	var ungranted []core.Title
	for i := range 257 {
		title := movie(core.MovieKey(int64(2000+i)), fmt.Sprintf("Starlight Extra %03d", i), "PG")
		title.Popularity, title.VoteCount = 300, 40000
		ungranted = append(ungranted, title)
	}
	if err := c.upsertMany(ctx, ungranted, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	t.Run("behind many that are not granted", check)

	t.Run("children inherit the parent rating", func(t *testing.T) {
		const visibleID, hiddenID = 4001, 4002
		var children []core.Title
		for _, id := range []int64{visibleID, hiddenID} {
			show := core.ShowKey(id)
			rating := "TV-PG"
			if id == hiddenID {
				rating = "TV-MA"
			}
			children = append(children,
				core.Title{Key: show, Type: core.TypeShow, Title: "Far Away", ContentRating: rating, Released: released},
				core.Title{Key: core.SeasonKey(id, 1), ShowKey: show, Type: core.TypeSeason, Season: 1, Title: "Star", ChildCount: 1, ContentRating: "TV-PG", Released: released},
				core.Title{Key: core.EpisodeKey(id, 1, 1), ShowKey: show, Type: core.TypeEpisode, Season: 1, Episode: 1, Title: "Star", ContentRating: "TV-PG", Released: released},
			)
		}
		if err := c.upsertMany(ctx, children, upsertOpts{browsable: true, detail: true}); err != nil {
			t.Fatal(err)
		}
		page, handled, err := c.StoredRootSearchPage(ctx, query, types, filters, core.SearchPageOrder{Sort: core.SortKey}, 0, 10, nil, nil, nil, nil)
		want := []core.RatingKey{exact, credit, first, second, core.SeasonKey(visibleID, 1), core.EpisodeKey(visibleID, 1, 1)}
		slices.Sort(want)
		var keys []core.RatingKey
		for _, item := range page.Items {
			keys = append(keys, item.Key)
		}
		if err != nil || !handled || page.Total != len(want) || !slices.Equal(keys, want) {
			t.Fatalf("keys=%v total=%d handled=%v err=%v, want %v", keys, page.Total, handled, err, want)
		}
	})
}
