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

// labelShareFixture holds films, half of them rated above a limit, and gives
// 0, 1, 20 and half of them a label.
func labelShareFixture(t *testing.T, films int) *Catalog {
	t.Helper()
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for i := range films {
		film := core.Title{Key: core.MovieKey(int64(100 + i)), Type: core.TypeMovie, Title: fmt.Sprintf("Film %04d", i*7919%films), Year: 1990 + i%30,
			Released: c.now().Add(-time.Duration(i+1) * time.Hour), Rating: float64(i%9) + 1, Popularity: float64(i % 50), ContentRating: []string{"PG", "R"}[i%2],
			Genres: []string{[]string{"Drama", "Comedy", "War"}[i%3]}, Studios: []string{fmt.Sprint("Studio ", i%5)}, Countries: []string{[]string{"US", "FR"}[i%2]},
			Keywords: []string{fmt.Sprint("word ", i%4)}, Language: []string{"en", "fr"}[i%2]}
		if i%40 == 0 {
			film.CollectionID, film.CollectionName = 9, " Named "
		}
		titles = append(titles, film)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for i, title := range titles {
		var tags []string
		if i == 6 {
			tags = append(tags, "one")
		}
		if i < 200 && i%10 == 2 {
			tags = append(tags, "twenty")
		}
		if i%2 == 0 {
			tags = append(tags, "half")
		}
		if i%14 == 0 {
			tags = append(tags, "kept away")
		}
		for _, tag := range tags {
			if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)`, title.Key, tag); err != nil {
				t.Fatal(err)
			}
		}
	}
	return c
}

// A share limited to a label shows the films that carry it, each app the same
// ones, whether the page starts from the labelled films or from the list.
func TestLabelShareShowsExactlyTheLabelledFilms(t *testing.T) {
	c := labelShareFixture(t, 400)
	ctx := t.Context()
	facets := []string{"genre", "studio", "studioAll", "country", "countryAll", "keyword", "year", "decade", "language", "contentRating", "contentRatingLevel", "firstCharacter", "tag"}
	sizes := map[string]int{}
	for _, f := range []core.Filter{
		{IncludeCollectionNames: []string{"nobody"}},
		{IncludeCollectionNames: []string{" ONE "}},
		{IncludeCollectionNames: []string{"twenty"}},
		{IncludeCollectionNames: []string{"twenty", "named"}},
		{IncludeCollectionNames: []string{"half"}},
		{IncludeCollectionNames: []string{"half"}, ExcludeCollectionNames: []string{"kept away"}},
		{IncludeCollectionNames: []string{"half", "named"}, MaxContentRating: "PG", ExcludeGenres: []string{"War"}},
	} {
		f.Type = core.TypeMovie
		name := fmt.Sprintf("%q without %q", f.IncludeCollectionNames, f.ExcludeCollectionNames)
		where, args, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, sort := range []core.SortOrder{core.SortTitle, core.SortAdded, core.SortRating, core.SortPopularity} {
			q := core.BrowseQuery{Filter: f, Sort: sort, Limit: 15}
			var want []core.RatingKey
			rows, err := c.db.QueryContext(ctx, "SELECT t.key FROM catalog_titles t WHERE "+where+" ORDER BY "+browseOrder(q)+browseKeyOrder("t", q), args...)
			if err != nil {
				t.Fatal(err)
			}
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
			rows.Close()
			sizes[name] = len(want)
			for q.Offset = 0; q.Offset <= len(want); q.Offset += q.Limit {
				page, err := c.Browse(core.WithBoundedItemTotals(ctx), q)
				if err != nil {
					t.Fatal(err)
				}
				var got []core.RatingKey
				for _, item := range page.Items {
					got = append(got, item.Key)
				}
				if expect := want[q.Offset:min(len(want), q.Offset+q.Limit)]; !slices.Equal(got, expect) || page.Total != len(want) {
					t.Fatalf("%s by %s from %d: %v of %d, want %v of %d", name, sort, q.Offset, got, page.Total, expect, len(want))
				}
			}
		}
		for _, facet := range facets {
			query, err := c.facetCountSQL(facet, where)
			if err != nil {
				t.Fatal(err)
			}
			var want []core.FacetValue
			rows, err := c.db.QueryContext(ctx, query, args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var v core.FacetValue
				if err := rows.Scan(&v.Key, &v.Count); err != nil {
					t.Fatal(err)
				}
				want = append(want, v)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
			got, err := c.FacetFilter(ctx, f, facet)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.EqualFunc(got, want, func(a, b core.FacetValue) bool { return a.Key == b.Key && a.Count == b.Count }) {
				t.Fatalf("%s, %s: %v, want %v", name, facet, got, want)
			}
		}
	}
	if sizes[`["nobody"] without []`] != 0 || sizes[`[" ONE "] without []`] != 1 || sizes[`["twenty"] without []`] != 20 || sizes[`["half"] without []`] != 200 {
		t.Fatalf("the labels are on %v films", sizes)
	}
}

// Opening the films of such a share costs what the label is on, not what the
// library holds.
func TestLabelShareDoesNotReadTheLibrary(t *testing.T) {
	steps := func(films int) map[string]int64 {
		c := labelShareFixture(t, films)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's work")
		}
		ctx := t.Context()
		// A server has statistics.
		if _, err := c.db.ExecContext(ctx, "ANALYZE"); err != nil {
			t.Fatal(err)
		}
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		out := map[string]int64{}
		for _, label := range []string{"nobody", "one", "twenty"} {
			f := core.Filter{Type: core.TypeMovie, IncludeCollectionNames: []string{label}}
			measured, stats := store.WithQueryStats(core.WithBoundedItemTotals(ctx))
			if _, err := c.Browse(measured, core.BrowseQuery{Filter: f, Sort: core.SortTitle, Limit: 50}); err != nil {
				t.Fatal(err)
			}
			for _, facet := range []string{"genre", "studioAll"} {
				if _, err := c.FacetFilter(measured, f, facet); err != nil {
					t.Fatal(err)
				}
			}
			for _, stmt := range stats.Statements() {
				if !strings.Contains(stmt.SQL, "catalog_titles t") || strings.Contains(stmt.SQL, "WHERE t.key IN") {
					continue
				}
				n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
				if err != nil {
					t.Fatal(err)
				}
				out[label] += n
			}
		}
		return out
	}
	small, large := steps(400), steps(2000)
	for label, n := range small {
		if n == 0 || large[label] > n+n/5 {
			t.Errorf("%s: %d steps with 400 films, %d with 2,000", label, n, large[label])
		}
	}
}
