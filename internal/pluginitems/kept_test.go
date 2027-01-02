package pluginitems

import (
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeptScale(t *testing.T) {
	if os.Getenv("ETHER_KEPT_SCALE") != "1" {
		t.Skip("set ETHER_KEPT_SCALE=1 to populate 250,000 demo rows")
	}
	ctx := t.Context()
	db := store.OpenTest(t)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		"CREATE TEMP TABLE plugin_items(seq BIGINT UNIQUE,item_ref TEXT PRIMARY KEY,parent_ref TEXT,library_id BIGINT,level TEXT,sort_title TEXT)",
		"CREATE INDEX demo_sort ON plugin_items(library_id,level,sort_title)",
		"CREATE TEMP TABLE state_watch(rating_key BIGINT,view_count BIGINT,view_offset_ns BIGINT,last_viewed_at BIGINT,user_rating BIGINT)",
		"CREATE TEMP TABLE state_history_rank(rating_key BIGINT,user_id BIGINT,lifetime_views BIGINT)",
		"CREATE TEMP TABLE watchlist_items(item_key BIGINT)",
		"CREATE TEMP TABLE state_playlist_items(rating_key BIGINT)",
		"CREATE TEMP TABLE favorites_items(kind TEXT,subject_id TEXT)",
		`INSERT INTO plugin_items WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<250000)
 SELECT i,'item-'||i,CASE WHEN i%50=1 THEN '' WHEN i%50=2 THEN 'item-'||(i-1) ELSE 'item-'||(i-((i-1)%50)+1) END,1,CASE WHEN i%50=1 THEN 'artist' WHEN i%50=2 THEN 'album' ELSE 'track' END,'demo-'||i FROM n`,
		"ANALYZE plugin_items",
	} {
		if _, err = tx.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO state_playlist_items SELECT seq+? FROM plugin_items WHERE seq%50=3", core.PluginKeyOffset); err != nil {
		t.Fatal(err)
	}
	plan := browseQueryPlan{driver: &browseDriver{cteSQL: keptRefs}, baseWhere: "i.library_id=1 AND i.level='artist'", countWhere: "i.library_id=1 AND i.level='artist'"}
	pg := store.DialectOf(db) == store.Postgres
	page, args := plan.pageSQLAndArgs(pg, "i.item_ref,i.sort_title", plan.baseWhere, nil, "i.sort_title", 50)
	count, _ := plan.countSQLAndArgs(pg)
	for n := 0; n < 4; n++ {
		start := time.Now()
		rows, err := tx.QueryContext(ctx, page, args...)
		if err != nil {
			t.Fatal(err)
		}
		num := 0
		for rows.Next() {
			num++
		}
		rows.Close()
		if rows.Err() != nil || num != 50 {
			t.Fatalf("page %d %v", num, rows.Err())
		}
		elapsed := time.Since(start)
		start = time.Now()
		if err = tx.QueryRowContext(ctx, count).Scan(&num); err != nil || num != 5000 {
			t.Fatalf("count %d %v", num, err)
		}
		t.Logf("pg=%v page=%v count=%v", pg, elapsed, time.Since(start))
	}
}
