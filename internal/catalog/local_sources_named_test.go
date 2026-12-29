package catalog

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func ownFolderCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, ctx := matrixSearchCatalog(t)
	for _, member := range []struct {
		source string
		key    core.RatingKey
	}{{"local:1", core.MovieKey(2)}, {"local:2", core.MovieKey(8)}, {"local:2", core.MovieKey(9)}} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, member.source, int64(member.key)); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// A search asks once which own folders hold a title of that name and leaves the
// others out: the answer has to be that of a browse of the library, whether the
// folder is small or large.
func TestLocalSourcesNamed(t *testing.T) {
	c := ownFolderCatalog(t)
	ctx := t.Context()
	sources := []string{"local:1", "local:2", "local:3"}
	check := func(state string) {
		t.Helper()
		for query, want := range map[string][]string{
			"matrix": {"local:1"}, "MATRI": {"local:1"}, "trix": {"local:1", "local:2"}, "ma": {"local:1"}, "dot the": {"local:2"}, "matria": nil, "100%": nil,
		} {
			got, err := c.LocalSourcesNamed(ctx, sources, query)
			if err != nil {
				t.Fatal(err)
			}
			if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, want) {
				t.Errorf("%s: %q is in %v, want %v", state, query, names, want)
			}
		}
	}
	check("a few own titles")
	if _, err := c.db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) SELECT 'local:3',5000000+i FROM n`, localSourceFew+1); err != nil {
		t.Fatal(err)
	}
	check("many own titles")
}

// Every page asks for all its titles whether an own folder holds them. For the
// titles it doesn't hold the catalogue's rows must not be read.
func TestOwnFolderReadsOnlyItsMembersFromTheCatalogue(t *testing.T) {
	c := ownFolderCatalog(t)
	filter := core.Filter{Type: core.TypeMovie, CatalogueSources: []string{"local:1"}}
	titleReads := func(keys ...core.RatingKey) (map[core.RatingKey]core.Title, int64) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		titles, err := c.LocalLibraryTitles(ctx, filter, keys)
		if err != nil {
			t.Fatal(err)
		}
		var reads int64
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "catalog_titles") {
				reads += statement.Count
			}
		}
		return titles, reads
	}
	if titles, reads := titleReads(core.MovieKey(1), core.MovieKey(3), core.MovieKey(4)); len(titles) != 0 || reads != 0 {
		t.Errorf("titles of other libraries = %v after %d reads of the catalogue, want none", titles, reads)
	}
	if titles, _ := titleReads(core.MovieKey(1), core.MovieKey(2), core.MovieKey(8)); len(titles) != 1 || titles[core.MovieKey(2)].Title != "The Matrix" {
		t.Errorf("titles of the own folder = %v, want The Matrix alone", titles)
	}
}
