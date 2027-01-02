package catalog

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The repair ends with a batch that finds too few titles to fill it, and reads it once
// more with the writer held. It must not look for them among the episodes.
func TestSourceAliasRepairEndsWithTheSeries(t *testing.T) {
	read := func(episodes int) (pages int64) {
		t.Helper()
		ctx, dir := t.Context(), t.TempDir()
		path := filepath.Join(dir, "ether.db")
		db, err := store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		c, err := New(db, nil, config.Catalog{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		add := func(kind core.MediaType, first core.RatingKey, titles int) {
			t.Helper()
			if _, err := db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 WHERE ?>0 UNION ALL SELECT i+1 FROM n WHERE i<?)
				INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title) SELECT ?+i,?,1+i,'t','t' FROM n`, titles, titles, int64(first), string(kind)); err != nil {
				t.Fatal(err)
			}
		}
		add(core.TypeMovie, core.MovieKey(1), 250)
		add(core.TypeShow, core.ShowKey(1), 250)
		add(core.TypeEpisode, core.RatingKey(episodeKeyStart), episodes)

		defer store.AccountSQLiteWork(path)()
		if err := c.RepairSourceAliases(ctx); err != nil {
			t.Fatal(err)
		}
		var left int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_alias_repair`).Scan(&left); err != nil || left != 0 {
			t.Fatalf("the repair did not end: %d, %v", left, err)
		}
		for query, cost := range store.SQLiteWork(path) {
			if strings.HasPrefix(query, "SELECT key FROM catalog_titles") {
				pages += cost.Pages
			}
		}
		return pages
	}
	none, many := read(0), read(20_000)
	if none == 0 || many > 2*none {
		t.Fatalf("the repair read %d pages without episodes and %d with 20,000", none, many)
	}
}
