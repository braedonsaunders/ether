package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A title written while the changes of a rebuild are applied to the live copy: its
// trigger has put its row there before the rebuild does.
func TestRankCatchUpLeavesWhatATriggerWroteMeanwhile(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("SQLite has one writer")
	}
	ctx := t.Context()
	key := int64(core.MovieKey(77))
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,'movie','One',3,1)`, key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_rank_pending(key) VALUES(?) ON CONFLICT(key) DO NOTHING`, key); err != nil {
		t.Fatal(err)
	}
	live, err := catalogMeta(ctx, c.db, "rank_side")
	if err != nil {
		t.Fatal(err)
	}
	statements := rankCatchUp("catalog_rank_" + live)
	for i, statement := range statements {
		if i == 1 {
			if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET year=1999 WHERE key=?`, key); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	var year int
	if err := c.db.QueryRowContext(ctx, `SELECT year FROM catalog_rank WHERE key=?`, key).Scan(&year); err != nil || year != 1999 {
		t.Fatalf("the rank has year %d, %v", year, err)
	}
}
