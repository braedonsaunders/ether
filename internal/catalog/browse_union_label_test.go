package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// labelShareSeries adds series beside the films of labelShareFixture: with a
// date, without one and with a coming one.
func labelShareSeries(t *testing.T, c *Catalog) {
	t.Helper()
	var titles []core.Title
	for i := range 30 {
		show := core.Title{Key: core.ShowKey(int64(9000 + i)), Type: core.TypeShow, Title: fmt.Sprintf("Film %04d", i*11), Year: 2000 + i,
			Rating: float64(i % 9), Popularity: float64(i % 7), ContentRating: []string{"TV-PG", "TV-MA"}[i%2]}
		switch i % 5 {
		case 0, 1, 2:
			show.Released = c.now().Add(-time.Duration(i*13) * time.Hour)
		case 3:
			show.Released = c.now().Add(time.Duration(i) * time.Hour)
		}
		titles = append(titles, show)
	}
	if err := c.upsertMany(t.Context(), titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
}

func labelShareUnions() [][]core.Filter {
	var out [][]core.Filter
	for _, share := range []core.Filter{
		{IncludeCollectionNames: []string{"nobody"}},
		{IncludeCollectionNames: []string{" ONE "}},
		{IncludeCollectionNames: []string{"twenty", "named"}},
		{IncludeCollectionNames: []string{"half"}, ExcludeCollectionNames: []string{"kept away"}, MaxContentRating: "PG"},
		{},
	} {
		for _, known := range []bool{false, true} {
			movies, some, shows := share, share, core.Filter{MaxContentRating: share.MaxContentRating}
			movies.Type, some.Type, shows.Type = core.TypeMovie, core.TypeMovie, core.TypeShow
			some.Genres = []string{"War"}
			movies.KnownAddedDate, some.KnownAddedDate, shows.KnownAddedDate = known, known, known
			out = append(out, []core.Filter{movies, shows}, []core.Filter{some, movies, shows}, []core.Filter{some}, []core.Filter{movies, {Type: core.TypeMovie, Genres: []string{"War"}, KnownAddedDate: known}, shows})
		}
	}
	return out
}

// A list over all libraries shows a viewer whose films are limited to a label
// what each library admits, in the order of the list.
func TestTitleUnionShowsExactlyTheLabelledFilms(t *testing.T) {
	c := labelShareFixture(t, 200)
	labelShareSeries(t, c)
	ctx := t.Context()
	now := c.now().Unix()
	for n, filters := range labelShareUnions() {
		var predicates []string
		var args []any
		for _, f := range filters {
			where, values, err := c.browseWhere(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			predicates, args = append(predicates, "("+where+")"), append(args, values...)
		}
		for _, sort := range []core.SortOrder{core.SortAdded, core.SortTitle, core.SortRating, core.SortReleased, core.SortPopularity, core.SortKey} {
			for _, desc := range []bool{false, true} {
				value, direction, tie := browseSortColumn("t", "", sort), " ASC", "ASC"
				if sort == core.SortAdded {
					// None of these series has an episode.
					value = fmt.Sprintf("CASE WHEN t.released_ts<=%d THEN t.released_ts ELSE 0 END", now)
				}
				if sort != core.SortTitle && sort != core.SortKey {
					value = "NULLIF(" + value + ",0)"
				}
				if desc {
					direction = " DESC"
				} else if sort == core.SortReleased {
					tie = "DESC"
				}
				rows, err := c.db.QueryContext(ctx, "SELECT t.key FROM catalog_titles t WHERE "+strings.Join(predicates, " OR ")+
					" ORDER BY "+value+direction+" NULLS LAST, t.key "+tie, args...)
				if err != nil {
					t.Fatal(err)
				}
				var want []core.RatingKey
				for rows.Next() {
					var key core.RatingKey
					if err := rows.Scan(&key); err != nil {
						t.Fatal(err)
					}
					want = append(want, key)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				for _, bounded := range []bool{false, true} {
					ctx := ctx
					if bounded {
						ctx = core.WithBoundedItemTotals(ctx)
					}
					for _, offset := range []int{0, 7, len(want)} {
						page, err := c.BrowseTitleUnion(ctx, core.BrowseQuery{Sort: sort, Desc: desc, Offset: offset, Limit: 15, DirectTitleUnion: true}, filters)
						if err != nil {
							t.Fatal(err)
						}
						var got []core.RatingKey
						for _, title := range page.Items {
							got = append(got, title.Key)
						}
						from := min(offset, len(want))
						if !slices.Equal(got, want[from:min(from+15, len(want))]) || page.Total != len(want) {
							t.Fatalf("share %d, %s, descending %t, bounded %t, from %d: got %v of %d, want %v of %d", n, sort, desc, bounded, offset,
								got, page.Total, want[from:min(from+15, len(want))], len(want))
						}
					}
				}
			}
		}
	}
}

// Such a list costs what the label is on, not what the library holds.
func TestTitleUnionOfLabelShareDoesNotReadTheLibrary(t *testing.T) {
	steps := func(films int) map[string]int64 {
		c := labelShareFixture(t, films)
		labelShareSeries(t, c)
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
		for _, label := range []string{"nobody", "one", "twenty"} {
			for _, sort := range []core.SortOrder{core.SortAdded, core.SortTitle, core.SortRating} {
				measured, stats := store.WithQueryStats(core.WithBoundedItemTotals(ctx))
				if _, err := c.BrowseTitleUnion(measured, core.BrowseQuery{Sort: sort, Desc: true, Limit: 20}, []core.Filter{
					{Type: core.TypeMovie, IncludeCollectionNames: []string{label}, KnownAddedDate: true}, {Type: core.TypeShow, KnownAddedDate: true},
				}); err != nil {
					t.Fatal(err)
				}
				for _, stmt := range stats.Statements() {
					if !strings.Contains(stmt.SQL, "sort_value") && !strings.Contains(stmt.SQL, "title_union_total") {
						continue
					}
					n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
					if err != nil {
						t.Fatal(err)
					}
					out[label+" by "+string(sort)] += n
				}
			}
		}
		return out
	}
	small, large := steps(400), steps(2000)
	for name, n := range small {
		if n == 0 || large[name] > n+n/5 {
			t.Errorf("%s: %d steps with 400 films, %d with 2,000", name, n, large[name])
		}
	}
}
