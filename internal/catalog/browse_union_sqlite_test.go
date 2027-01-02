package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// unionOrderFixture holds films and series that share dates, years, lengths,
// ratings and popularities with each other, and some that have none.
func unionOrderFixture(t *testing.T, films int) *Catalog {
	t.Helper()
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for i := range films + films/4 {
		title := core.Title{Key: core.MovieKey(int64(100 + i)), Type: core.TypeMovie, Title: fmt.Sprintf("Title %d", i*7919%(films/3)), Genres: []string{[]string{"Drama", "War"}[i%2]}}
		if i >= films {
			title.Key, title.Type = core.ShowKey(int64(100+i)), core.TypeShow
		}
		title.ContentRating = []string{"PG", "R", "NC-17", "", "TV-MA", "G", "18+"}[i%7]
		switch n := i % 11; {
		case n == 0: // without a date
		case n == 1:
			title.Released = time.Unix(-86400*int64(i%40+1), 0)
		default:
			title.Released = c.now().Add(-time.Duration(i%60+1) * 24 * time.Hour)
		}
		if i%3 != 0 {
			title.Year, title.Runtime, title.Rating, title.Popularity = 1980+i%9, time.Duration(80+i%6)*time.Minute, float64(i%5)+1, float64(i%4)*2.5
		}
		titles = append(titles, title)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for i, title := range titles {
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET fetched_at=? WHERE key=?`, 1000+i%8, title.Key); err != nil {
			t.Fatal(err)
		}
		if i%9 == 0 {
			if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES(7,?,1,?)`, title.Key, 5000+i%5); err != nil {
				t.Fatal(err)
			}
		}
	}
	return c
}

var unionOrders = []core.BrowseQuery{
	{Sort: core.SortReleased}, {Sort: core.SortYear}, {Sort: core.SortDuration}, {Sort: core.SortPopularity}, {Sort: core.SortContentRating},
	{Sort: core.SortUpdated}, {Sort: core.SortRating}, {Sort: core.SortTitle}, {Sort: core.SortKey}, {Sort: core.SortLastViewed, SortLastViewed: true, SortViewerID: 7},
}

// Read apart and in the order of an index, films and series stand where the one
// question for all of them puts them.
func TestTitleUnionKeepsItsOrderReadByType(t *testing.T) {
	c := unionOrderFixture(t, 160)
	ctx := t.Context()
	keepUnionPages(t, c)
	sought := map[core.SortOrder]bool{}
	defer func(size int) { titleUnionWindowSize = size }(titleUnionWindowSize)
	titleUnionWindowSize = 21 // ends inside equal values and inside those without one
	share := []string{"NC-17", "R", "TV-MA"}
	local := core.LocalCatalogueSource(77)
	for name, filters := range map[string][]core.Filter{
		"no limits":            {{Type: core.TypeMovie}, {Type: core.TypeShow}},
		"ratings kept away":    {{Type: core.TypeMovie, ExcludeContentRatings: share}, {Type: core.TypeShow, ExcludeContentRatings: share}},
		"nothing":              {{Type: core.TypeMovie, ContentRatings: []string{"TV-Y"}}, {Type: core.TypeShow, ContentRatings: []string{"TV-Y"}}},
		"few ratings":          {{Type: core.TypeMovie, ContentRatings: []string{"G"}}, {Type: core.TypeShow, ContentRatings: []string{"G"}}},
		"age limit":            {{Type: core.TypeMovie, MaxContentRating: "PG"}, {Type: core.TypeShow, MaxContentRating: "PG"}},
		"label kept away":      {{Type: core.TypeMovie, ExcludeCollectionNames: []string{"Named"}}, {Type: core.TypeShow}},
		"dated only":           {{Type: core.TypeMovie, KnownAddedDate: true}, {Type: core.TypeShow, KnownAddedDate: true}},
		"a genre and all":      {{Type: core.TypeMovie, Genres: []string{"War"}}, {Type: core.TypeMovie}, {Type: core.TypeShow}},
		"genre away":           {{Type: core.TypeMovie, ExcludeGenres: []string{"War"}}, {Type: core.TypeShow, ExcludeGenres: []string{"War"}}},
		"films":                {{Type: core.TypeMovie, ExcludeContentRatings: share}},
		"series":               {{Type: core.TypeShow}},
		"own files and all":    {{Type: core.TypeMovie, CatalogueSources: []string{local}}, {Type: core.TypeMovie}, {Type: core.TypeShow}},
		"own files":            {{Type: core.TypeMovie, CatalogueSources: []string{local}}, {Type: core.TypeShow}},
		"one library for both": {{ExcludeContentRatings: share}},
		"unwatched":            {{Type: core.TypeMovie, Group: watchedGroup(7, false)}, {Type: core.TypeShow, Group: watchedGroup(7, false)}},
		"watched":              {{Type: core.TypeMovie, Group: watchedGroup(7, true)}, {Type: core.TypeShow, Group: watchedGroup(7, true)}},
	} {
		var predicates []string
		var args []any
		for _, f := range filters {
			where, values, err := c.browseWhere(ctx, f)
			if err != nil {
				t.Fatal(name, err)
			}
			predicates, args = append(predicates, "("+where+")"), append(args, values...)
		}
		for _, q := range unionOrders {
			for _, desc := range []bool{false, true} {
				q.Desc, q.DirectTitleUnion, q.Offset, q.Limit = desc, true, 0, 1000
				old := newTitleUnionPlan(c.catalogueTitleRank(q, " FROM catalog_titles t WHERE ("+strings.Join(predicates, " OR ")+")", args), nil)
				rows, err := c.rankTitleUnion(ctx, old, q, 1000, nil)
				if err != nil {
					t.Fatal(name, q.Sort, err)
				}
				var got []core.RatingKey
				for q.Offset, q.Limit = 0, 7; q.Offset == len(got); q.Offset += q.Limit {
					page, err := c.BrowseTitleUnion(ctx, q, filters)
					if err != nil {
						t.Fatal(name, q.Sort, err)
					}
					if page.Total != len(rows) {
						t.Fatalf("%s, %s: %d titles, want %d", name, q.Sort, page.Total, len(rows))
					}
					for _, title := range page.Items {
						got = append(got, title.Key)
					}
				}
				var want []core.RatingKey
				for _, row := range rows {
					want = append(want, row.key)
				}
				q.Offset, q.Limit = 0, 7
				capped, err := c.BrowseTitleUnion(core.WithBoundedItemTotals(ctx), q, filters)
				if err != nil || capped.Total != len(want) || len(capped.Items) != min(7, len(want)) {
					t.Fatalf("%s, %s, capped total: %d titles of %d, want %d: %v", name, q.Sort, len(capped.Items), capped.Total, len(want), err)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s, %s, descending %t:\n got %v\nwant %v", name, q.Sort, desc, got, want)
				}
				// An app's pages come from kept windows of keys. The next one
				// begins behind the last title of the one before.
				got = got[:0]
				for q.Offset, q.Limit, q.DirectTitleUnion = 0, 7, false; q.Offset == len(got); q.Offset += q.Limit {
					measured, stats := store.WithQueryStats(ctx)
					page, err := c.BrowseCachedTitleUnion(measured, q, filters)
					if err != nil {
						t.Fatal(name, q.Sort, err)
					}
					for _, title := range page.Items {
						got = append(got, title.Key)
					}
					for _, stmt := range stats.Statements() {
						sought[q.Sort] = sought[q.Sort] || strings.Contains(stmt.SQL, " seek_source WHERE ")
					}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s, %s, descending %t, in windows:\n got %v\nwant %v", name, q.Sort, desc, got, want)
				}
			}
		}
	}
	for _, q := range unionOrders {
		// Last watched is read from the index in two parts.
		if want := titleUnionCanSeek(q.Sort) && !(q.SortLastViewed && store.DialectOf(c.db) == store.SQLite); sought[q.Sort] != want && want {
			t.Errorf("%s: no window began behind the last title", q.Sort)
		}
	}
}

// keepUnionPages gives a catalogue on its own what the server has beside it, so
// that pages and totals are kept.
func keepUnionPages(t *testing.T, c *Catalog) {
	t.Helper()
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS state_watch_listing(user_id BIGINT PRIMARY KEY, committed BIGINT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS watchlist_items_revision(user_id BIGINT PRIMARY KEY, generation BIGINT NOT NULL)",
	} {
		if _, err := c.db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := c.titleUnionRevision(t.Context(), titleUnionPlan{}); !ok {
		t.Fatal("pages aren't kept")
	}
}

// Somebody can see a plugin's library alone, no films and no series.
func TestTitleUnionOfAPluginLibraryAlone(t *testing.T) {
	c := newChunkTestCatalog(t)
	rank := core.TitleBrowseRank{PluginLibrary: 7, WholeItemScope: "all",
		SQL:           "SELECT 9000000000000001 AS rating_key, 2001 AS sort_value, 'a' AS sort_title UNION ALL SELECT 9000000000000002, 2002, 'b'",
		MembershipSQL: "SELECT 9000000000000001 AS rating_key UNION ALL SELECT 9000000000000002"}
	for _, q := range unionOrders {
		q.Limit = 5
		for name, ctx := range map[string]context.Context{"exact": t.Context(), "capped": core.WithBoundedItemTotals(t.Context())} {
			if page, err := c.BrowseTitleUnion(ctx, q, nil, rank); err != nil || page.Total != 2 || len(page.Items) != 2 {
				t.Errorf("%s, %s: %d of %d titles, %v; want 2", q.Sort, name, len(page.Items), page.Total, err)
			}
		}
	}
}

// A page costs what it shows, not what the library holds.
func TestTitleUnionOrdersEndWithTheirPage(t *testing.T) {
	steps := func(films int) map[string]int64 {
		c := unionOrderFixture(t, films)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's work")
		}
		ctx := t.Context()
		if _, err := c.db.ExecContext(ctx, "ANALYZE"); err != nil {
			t.Fatal(err)
		}
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		out := map[string]int64{}
		for _, q := range unionOrders {
			if q.Sort == core.SortKey || q.SortLastViewed {
				continue // The first is read as before; a tenth of the fixture is watched.
			}
			for _, desc := range []bool{false, true} {
				if desc && (q.Sort == core.SortRating || q.Sort == core.SortContentRating) {
					continue // These read a whole step of the few there are: one rating, one forbidden level.
				}
				q.Desc, q.Limit = desc, 10
				measured, stats := store.WithQueryStats(core.WithBoundedItemTotals(ctx))
				if _, err := c.BrowseTitleUnion(measured, q, []core.Filter{{Type: core.TypeMovie, ExcludeContentRatings: []string{"NC-17", "R"}}, {Type: core.TypeShow, ExcludeContentRatings: []string{"TV-MA"}}}); err != nil {
					t.Fatal(err)
				}
				for _, stmt := range stats.Statements() {
					if strings.Contains(stmt.SQL, "sort_value") {
						n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
						if err != nil {
							t.Fatal(err)
						}
						out[fmt.Sprintf("%s, descending %t", q.Sort, desc)] += n
					}
				}
			}
		}
		return out
	}
	small, large := steps(400), steps(2400)
	for order, n := range small {
		// Titles of one date or level stand together, so a little grows.
		if n == 0 || large[order] > 2*n {
			t.Errorf("%s: %d steps with 500 titles, %d with 3,000", order, n, large[order])
		}
	}
}

func watchedGroup(viewer int64, watched bool) *core.FilterGroup {
	return &core.FilterGroup{UserID: viewer, Watched: &watched}
}

// By name a page costs what it shows, too, while somebody plays a title, and with a library
// that has sources of its own: SQLite then went over other indexes and sorted every title.
// Far down it goes on behind the page before.
func TestByNameEndsWithItsPage(t *testing.T) {
	local := core.LocalCatalogueSource(77)
	lists := map[string][]core.Filter{
		"films":                  {{Type: core.TypeMovie}},
		"films and series":       {{Type: core.TypeMovie}, {Type: core.TypeShow}},
		"films with own sources": {{Type: core.TypeMovie, CatalogueSources: []string{"tmdb-movies", local}}},
		"unwatched films":        {{Type: core.TypeMovie, Group: watchedGroup(7, false)}},
		"unwatched":              {{Type: core.TypeMovie, Group: watchedGroup(7, false)}, {Type: core.TypeShow, Group: watchedGroup(7, false)}},
	}
	steps := func(films int) map[string]int64 {
		c := unionOrderFixture(t, films)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's work")
		}
		keepUnionPages(t, c)
		c.SetPlaybackPins(func(key core.RatingKey) bool { return key == core.MovieKey(105) })
		ctx := t.Context()
		if _, err := c.db.ExecContext(ctx, "ANALYZE"); err != nil {
			t.Fatal(err)
		}
		defer func(size int) { titleUnionWindowSize = size }(titleUnionWindowSize)
		titleUnionWindowSize = 10
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		out := map[string]int64{}
		for name, filters := range lists {
			for _, desc := range []bool{false, true} {
				for offset := 0; offset < 100; offset += 10 {
					q := core.BrowseQuery{Sort: core.SortTitle, Desc: desc, Offset: offset, Limit: 10}
					measured, stats := store.WithQueryStats(ctx)
					page, err := c.BrowseCachedTitleUnion(measured, q, filters)
					if err != nil || len(page.Items) != 10 {
						t.Fatalf("%s from %d: %d titles, %v", name, offset, len(page.Items), err)
					}
					for _, stmt := range stats.Statements() {
						if strings.Contains(stmt.SQL, "sort_value") {
							n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
							if err != nil {
								t.Fatal(err)
							}
							key := fmt.Sprintf("%s, descending %t", name, desc)
							out[key] = max(out[key], n)
						}
					}
				}
				q := core.BrowseQuery{Sort: core.SortTitle, Desc: desc, Limit: 10, NoTotal: true, Filter: filters[0]}
				measured, stats := store.WithQueryStats(ctx)
				if page, err := c.Browse(measured, q); err != nil || len(page.Items) != 10 {
					t.Fatalf("%s, one library: %d titles, %v", name, len(page.Items), err)
				}
				for _, stmt := range stats.Statements() {
					if strings.Contains(stmt.SQL, "ORDER BY t.sort_title") {
						n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
						if err != nil {
							t.Fatal(err)
						}
						out[fmt.Sprintf("%s, one library, descending %t", name, desc)] += n
					}
				}
			}
		}
		return out
	}
	// What a viewer has watched is few titles, which are found by the viewer's own rows.
	if (titleUnionScopes{scopes: []titleUnionCountScope{{filter: core.Filter{Type: core.TypeMovie, Group: watchedGroup(7, true)}}}}).walkable() {
		t.Error("the watched titles are looked for among all")
	}
	small, large := steps(400), steps(2400)
	for list, n := range small {
		if n == 0 || large[list] > 2*n {
			t.Errorf("%s: %d steps with 500 titles, %d with 3,000", list, n, large[list])
		}
	}
}
