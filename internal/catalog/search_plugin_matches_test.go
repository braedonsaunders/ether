package catalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Beside films and shows, plugin items are counted in the total and ranked only
// for a page they can reach. Pages and totals are those of one list of all.
func TestPluginItemsBesideFilmsAreCountedAndRankedOnlyWhereTheyShow(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithSearchLocalOnly(t.Context())
	released := c.now().Add(-72 * time.Hour)
	var titles []core.Title
	for i := range 12 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(1 + i)), Type: core.TypeMovie, Title: []string{"The Pine %d", "Behind the Pine %d"}[i%2], Released: released, Popularity: float64(i)})
		titles[i].Title = fmt.Sprintf(titles[i].Title, i)
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	c.RunPostgresStoredLexicon(ctx)
	if _, err := c.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS plugin_catalogue_revision(id INTEGER PRIMARY KEY,revision BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS plugin_catalogue_schema_revision(id INTEGER PRIMARY KEY,revision BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"plugin_catalogue_revision", "plugin_catalogue_schema_revision"} {
		if _, err := c.db.ExecContext(ctx, `INSERT INTO `+table+`(id,revision) VALUES(1,1) ON CONFLICT(id) DO UPDATE SET revision=1`); err != nil {
			t.Fatal(err)
		}
	}
	// Two libraries that share one item, and one source with a form for counting.
	base := 0.50 // below every film
	source := func(from, to int, name int) core.StoredPluginSearchRank {
		var rows [][4]any
		for i := from; i < to; i++ {
			rows = append(rows, [4]any{core.PluginKey(int64(i)), name, base + float64(i)/1000, float64(i)})
		}
		raw, _ := json.Marshal(rows)
		sql := "SELECT CAST(value->>0 AS BIGINT) AS key,CAST(value->>1 AS INTEGER) AS name_rank,CAST(value->>2 AS DOUBLE PRECISION) AS score,CAST(value->>3 AS DOUBLE PRECISION) AS popularity FROM "
		if store.DialectOf(c.db) == store.Postgres {
			return core.StoredPluginSearchRank{SQL: sql + "json_array_elements(CAST(? AS JSON))", Args: []any{string(raw)}}
		}
		return core.StoredPluginSearchRank{SQL: sql + "json_each(?)", Args: []any{string(raw)},
			CountSQL: "SELECT value->>0 AS key,value->>1 AS name_rank,0.0 AS score,0.0 AS popularity FROM json_each(?)", CountArgs: []any{string(raw)}}
	}
	plugins := []core.StoredPluginSearchRank{source(1, 21, 0), source(20, 31, 2)}
	films := []core.Filter{{Type: core.TypeMovie}}
	read := func(offset, limit int, noTotal bool, live ...core.Title) (core.CanonicalSearchPage, *store.QueryStats) {
		t.Helper()
		measured, stats := store.WithQueryStats(ctx)
		page, _, err := c.StoredRootSearchPage(measured, "the", []core.MediaType{core.TypeMovie}, films, core.SearchPageOrder{NoTotal: noTotal}, offset, limit, slices.Clone(plugins), live, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return page, stats
	}
	keys := func(page core.CanonicalSearchPage) (out []core.RatingKey) {
		for _, item := range page.Items {
			out = append(out, item.Key)
		}
		return out
	}
	whole, _ := read(0, 100, false)
	if whole.Total != 42 || len(whole.Items) != 42 || !whole.Named {
		t.Fatalf("total %d, %d items, named %t; want 12 films and 30 plugin items, one of them named like the word", whole.Total, len(whole.Items), whole.Named)
	}
	all := keys(whole)
	// The films first, then the items by score.
	for i, key := range all {
		if i < 12 && key.IsPluginKey() || i >= 12 && key != core.PluginKey(int64(30-(i-12))) {
			t.Fatalf("place %d is %d", i, key)
		}
	}
	pages := func() {
		t.Helper()
		for _, noTotal := range []bool{false, true} {
			for offset := range 45 {
				for _, limit := range []int{1, 5, 12} {
					page, _ := read(offset, limit, noTotal)
					want := all[min(offset, 42):min(offset+limit, 42)]
					if !slices.Equal(keys(page), want) || !noTotal && page.Total != 42 {
						t.Fatalf("%d from %d, without total %t: %v of %d, want %v", limit, offset, noTotal, keys(page), page.Total, want)
					}
				}
			}
		}
	}
	pages()
	// Items among the films that only contain the word.
	base = 0.71
	plugins = []core.StoredPluginSearchRank{source(1, 21, 0), source(20, 31, 2)}
	whole, _ = read(0, 100, false)
	if all = keys(whole); all[0].IsPluginKey() || !all[6].IsPluginKey() || !slices.ContainsFunc(all[6:], func(key core.RatingKey) bool { return !key.IsPluginKey() }) {
		t.Fatalf("the items don't stand among the films: %v", all)
	}
	pages()
	base = 0.50
	plugins = []core.StoredPluginSearchRank{source(1, 21, 0), source(20, 31, 2)}
	if store.DialectOf(c.db) == store.SQLite {
		read(0, 5, false)
		_, stats := read(0, 5, false)
		for _, stmt := range stats.Statements() {
			if strings.Contains(stmt.SQL, "stored_scored") && strings.Contains(stmt.SQL, "0.0 AS search_sort") || strings.Contains(stmt.SQL, "stored_scored") && strings.Contains(stmt.SQL, "value->>3") {
				t.Fatal("a page that the films fill ranked the plugins' items")
			}
			if strings.Contains(stmt.SQL, "COUNT(*),COALESCE(MAX(p.name_rank)") {
				t.Fatal("the plugins' items were counted again though nothing was written")
			}
		}
		// A write to a plugin library ends what is kept.
		plugins[0] = source(1, 21, 0)
		if _, err := c.db.ExecContext(ctx, `UPDATE plugin_catalogue_revision SET revision=2 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
		_, stats = read(0, 5, false)
		if !slices.ContainsFunc(stats.Statements(), func(stmt store.StatementStat) bool {
			return strings.Contains(stmt.SQL, "COUNT(*),COALESCE(MAX(p.name_rank)")
		}) {
			t.Fatal("the count outlived a write to a plugin library")
		}
	}
	// A live match that is stored too is one title; one that isn't is one more.
	live := []core.Title{{Key: core.PluginKey(5), Title: "The Fifth", SearchScore: 0.55}, {Key: core.PluginKey(99), Title: "The New", SearchScore: 0.55}}
	if page, _ := read(0, 5, false, live...); page.Total != 43 {
		t.Fatalf("with live matches: %d titles, want 43", page.Total)
	}
}
