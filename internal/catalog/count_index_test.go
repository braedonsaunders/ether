package catalog

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A total that has to ask every title reads them in the order of their rows, also beside
// the indexes of a database from v0.4.1. One that finds its few titles by an index of its
// own is left to it. The number is the same either way, and without the index, too.
func TestATotalOfEveryTitleReadsThemInTheOrderOfTheirRows(t *testing.T) {
	c := unionOrderFixture(t, 160)
	ctx := t.Context()
	if store.DialectOf(c.db) == store.SQLite {
		if _, err := c.db.ExecContext(ctx, `CREATE INDEX catalog_titles_type_browse_count ON catalog_titles(type,browsable,adult,release_known,released_ts)`); err != nil {
			t.Fatal(err)
		}
	}
	share := []string{"NC-17", "R", "TV-MA"}
	tests := map[string]struct {
		filter core.Filter
		every  bool
	}{
		"to PG-13":                {core.Filter{MaxContentRating: "PG-13"}, true},
		"ratings kept away":       {core.Filter{ExcludeContentRatings: share}, true},
		"a library, to PG-13":     {core.Filter{MaxContentRating: "PG-13", ManualLibraryID: 3, CatalogueSources: []string{"tmdb-movies", "tmdb-tv"}}, true},
		"unwatched, to PG-13":     {core.Filter{MaxContentRating: "PG-13", Group: watchedGroup(7, false)}, true},
		"watched, to PG-13":       {core.Filter{MaxContentRating: "PG-13", Group: watchedGroup(7, true)}, false},
		"a genre, to PG-13":       {core.Filter{MaxContentRating: "PG-13", Genres: []string{"War"}}, false},
		"a year, to PG-13":        {core.Filter{MaxContentRating: "PG-13", Years: []int{1983}}, false},
		"from a year on":          {core.Filter{MaxContentRating: "PG-13", YearFrom: 1984}, false},
		"a letter, to PG-13":      {core.Filter{MaxContentRating: "PG-13", FirstCharacter: "T"}, false},
		"a beginning, to PG-13":   {core.Filter{MaxContentRating: "PG-13", NameStartsWith: "Title 1"}, false},
		"well rated, to PG-13":    {core.Filter{MaxContentRating: "PG-13", MinRating: 3}, false},
		"only a label":            {core.Filter{MaxContentRating: "PG-13", IncludeCollectionNames: []string{"Family"}}, false},
		"only files of a library": {core.Filter{MaxContentRating: "PG-13", CatalogueSources: []string{core.LocalCatalogueSource(77)}}, false},
		"a list, to PG-13":        {core.Filter{MaxContentRating: "PG-13", IncludeKeys: []core.RatingKey{core.MovieKey(105), core.ShowKey(265)}}, false},
	}
	const name = "INDEXED BY " + keysetIndex
	count := func(f core.Filter) (int, bool) {
		t.Helper()
		where, args, err := c.browseWhere(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		measured, stats := store.WithQueryStats(ctx)
		total, err := c.countTitles(measured, c.db, f, where, args)
		if err != nil {
			t.Fatal(err)
		}
		named := false
		for _, stmt := range stats.Statements() {
			named = named || strings.Contains(stmt.SQL, name)
		}
		return total, named
	}
	limited := func(types ...core.MediaType) (filters []core.Filter) {
		for i, typ := range types {
			filters = append(filters, core.Filter{Type: typ, ExcludeContentRatings: share, ManualLibraryID: core.LibraryID(i + 1)})
		}
		return filters
	}
	unions := map[string][]core.Filter{
		"films and series":            limited(core.TypeMovie, core.TypeShow),
		"two libraries of each":       limited(core.TypeMovie, core.TypeShow, core.TypeMovie, core.TypeShow),
		"films and series, unwatched": limited(core.TypeMovie, core.TypeShow),
	}
	for i := range unions["films and series, unwatched"] {
		unions["films and series, unwatched"][i].Group = watchedGroup(7, false)
	}
	union := func(filters []core.Filter) (int, int) {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		page, err := c.BrowseTitleUnion(measured, core.BrowseQuery{Sort: core.SortTitle, Limit: 10, DirectTitleUnion: true}, filters)
		if err != nil {
			t.Fatal(err)
		}
		named := 0
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "COUNT(*)") {
				named += strings.Count(stmt.SQL, name)
				if strings.Contains(stmt.SQL, "UNION ALL SELECT 1 FROM catalog_titles t "+name) && strings.Contains(stmt.SQL, adultKeywordsProbe) {
					t.Error("the count looks up the keywords of each title")
				}
			}
		}
		return page.Total, named
	}
	totals := map[string]int{}
	read := func(there bool) {
		t.Helper()
		for list, tt := range tests {
			for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
				f := tt.filter
				f.Type = typ
				total, named := count(f)
				if want := there && tt.every; named != want {
					t.Errorf("%s, %s: the index is named %t, want %t", list, typ, named, want)
				}
				if before, ok := totals[list+string(typ)]; ok && before != total {
					t.Errorf("%s, %s: %d titles with the index and %d without", list, typ, before, total)
				}
				totals[list+string(typ)] = total
			}
		}
		for list, filters := range unions {
			total, named := union(filters)
			if (named == 2) != there || !there && named != 0 {
				t.Errorf("%s: the index is named %d times", list, named)
			}
			if before, ok := totals[list]; ok && before != total || total == 0 {
				t.Errorf("%s: %d titles, before %d", list, total, before)
			}
			totals[list] = total
		}
	}
	read(store.DialectOf(c.db) == store.SQLite)
	if totals["to PG-13movie"] == 0 || totals["unwatched, to PG-13movie"] == 0 {
		t.Error("nothing was counted")
	}
	// An update builds it only later, or it was lost.
	if _, err := c.db.ExecContext(ctx, `DROP INDEX `+keysetIndex); err != nil {
		t.Fatal(err)
	}
	c.titleIndexesMissing.Store(&map[string]bool{})
	if err := c.LoadTitleIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	read(false)
}

// So does the count behind a list that first says only that it has more than a thousand
// titles, as the lists of Jellyfin and Emby do.
func TestTheCountBehindALongListReadsTitlesInTheOrderOfTheirRows(t *testing.T) {
	c := unionOrderFixture(t, 3200)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL takes no hints")
	}
	ctx := core.WithBoundedItemTotals(t.Context())
	share := []string{"NC-17", "R", "TV-MA"}
	for name, tt := range map[string]struct {
		filter core.Filter
		every  bool
	}{
		"ratings kept away": {core.Filter{Type: core.TypeMovie, ExcludeContentRatings: share}, true},
		"with a genre":      {core.Filter{Type: core.TypeMovie, ExcludeContentRatings: []string{"NC-17"}, Genres: []string{"War"}}, false},
	} {
		where, args, err := c.browseWhere(t.Context(), tt.filter)
		if err != nil {
			t.Fatal(err)
		}
		want, err := c.countTitles(t.Context(), c.db, tt.filter, where, args)
		if err != nil || want <= itemTotalCap {
			t.Fatalf("%s: %d titles, %v", name, want, err)
		}
		measured, stats := store.WithQueryStats(ctx)
		page, err := c.Browse(measured, core.BrowseQuery{Sort: core.SortTitle, Limit: 10, Filter: tt.filter})
		if err != nil || page.Total != want {
			t.Fatalf("%s: a total of %d, want %d, %v", name, page.Total, want, err)
		}
		counted, named := false, false
		for _, stmt := range stats.Statements() {
			if strings.HasPrefix(stmt.SQL, "SELECT COUNT(*) FROM catalog_titles t") {
				counted, named = true, strings.Contains(stmt.SQL, "INDEXED BY "+keysetIndex)
				if strings.Contains(stmt.SQL, adultKeywordsProbe) {
					t.Errorf("%s: the count looks up the keywords of each title", name)
				}
			}
		}
		if !counted || named != tt.every {
			t.Errorf("%s: counted %t, the index is named %t, want %t", name, counted, named, tt.every)
		}
	}
}
