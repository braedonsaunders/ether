package collections

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// #1729: a catalog_titles row trigger took collections_release_lock for
// every write to a collection member and held it to commit, so a sync
// chunk queued behind a scan until its retry budget ran out. Two writers
// now change members of different collections at the same time, neither
// holding the lock, and the released-collection count stays exact before
// and after the fold.
func TestCatalogueWritersDoNotTakeCollectionReleaseLock(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("SQLite admits one writer at a time")
	}
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Movies 1 and 2 are released, 3 and 4 are not yet.
	run(`INSERT INTO catalog_titles(key,type,title,released_ts,browsable) VALUES
		(?,'movie','One',100,1),(?,'movie','Two',100,1),(?,'movie','Three',900,1),(?,'movie','Four',900,1)`,
		int64(core.MovieKey(1)), int64(core.MovieKey(2)), int64(core.MovieKey(3)), int64(core.MovieKey(4)))
	run(`INSERT INTO collections_specs(id,owner_user_id,spec_json,browse_mode,browse_type,last_built_at,build_hash)
		VALUES(11,0,'{}',1,'movie',1,'built'),(12,0,'{}',1,'movie',1,'built'),(13,0,'{}',1,'movie',1,'built')`)
	run(`INSERT INTO collections_members(spec_id,pos,key) VALUES(11,0,?),(12,0,?),(13,0,?)`,
		int64(core.MovieKey(1)), int64(core.MovieKey(3)), int64(core.MovieKey(4)))
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Unix(500, 0) }
	released := func(stage string, want int) {
		t.Helper()
		_, total, err := catalog.NewMirror(db, now).OwnedCollectionSelection(0, core.TypeMovie).Page(ctx, nil, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if total != want {
			t.Fatalf("%s: %d released collections, want %d", stage, total, want)
		}
	}
	released("seeded", 1)

	begin := func() *sql.Tx {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback() })
		return tx
	}
	// The scan releases movies 3 and 4 early and leaves its transaction open.
	scan := begin()
	if _, err := scan.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=200 WHERE key IN (?,?)`,
		int64(core.MovieKey(3)), int64(core.MovieKey(4))); err != nil {
		t.Fatal(err)
	}
	// The sync moves movie 1's release past the clock. It finds the lock
	// free while the scan is open, and commits first.
	sync := begin()
	var free int
	if err := sync.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT id FROM collections_release_lock WHERE id=1 FOR UPDATE SKIP LOCKED) l`).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if free != 1 {
		t.Fatal("a catalogue write holds collections_release_lock")
	}
	if _, err := sync.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=800 WHERE key=?`, int64(core.MovieKey(1))); err != nil {
		t.Fatal(err)
	}
	if err := sync.Commit(); err != nil {
		t.Fatal(err)
	}
	released("after the sync commits", 0) // 11 left
	if err := scan.Commit(); err != nil {
		t.Fatal(err)
	}
	released("after the scan commits", 2) // 12 and 13 joined
	if err := c.FoldCommittedCounters(ctx); err != nil {
		t.Fatal(err)
	}
	released("after the fold", 2)
	var queued, stale int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM collections_release_pending),
		(SELECT COUNT(*) FROM collections_release_projection p JOIN collections_release_source s ON s.id=p.id
		 WHERE p.release_at IS DISTINCT FROM s.release_at)`).Scan(&queued, &stale); err != nil {
		t.Fatal(err)
	}
	if queued != 0 || stale != 0 {
		t.Fatalf("after the fold: %d keys still queued, %d collections with a stale release", queued, stale)
	}
}

// After a rebuild every collection can be queued. Its first released
// member proves presence, even when there are many more behind it.
func TestQueuedCollectionPageStopsAtReleasedMember(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const series = `WITH RECURSIVE nums(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM nums WHERE i<64) `
	exec(series+`INSERT INTO catalog_titles(key,type,title,released_ts,browsable)
		SELECT CAST(? AS BIGINT)+i,'movie','Film',100,1 FROM nums`, core.MovieKey(0))
	exec(series + `INSERT INTO collections_specs(id,owner_user_id,spec_json,browse_mode,browse_type,last_built_at,build_hash)
		SELECT i,0,'{}',1,'movie',1,'built' FROM nums WHERE i<=40`)
	exec(series+`INSERT INTO collections_members(spec_id,pos,key)
		SELECT s.id,i,CAST(? AS BIGINT)+i FROM collections_specs s CROSS JOIN nums`, core.MovieKey(0))
	exec("ANALYZE collections_members")
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	selection := catalog.NewMirror(db, func() time.Time { return time.Unix(500, 0) }).OwnedCollectionSelection(0, core.TypeMovie)
	measured, stats := store.WithQueryStats(ctx)
	ids, total, err := selection.Page(measured, nil, 0, 30)
	if err != nil || len(ids) != 30 || total != 40 {
		t.Fatalf("ids %v, total %d: %v", ids, total, err)
	}
	if store.DialectOf(db) == store.Postgres {
		var members float64
		for _, st := range stats.Statements() {
			if !strings.Contains(st.SQL, "collections_release_spec_pending") {
				continue
			}
			var raw []byte
			if err := db.QueryRowContext(ctx, "EXPLAIN (ANALYZE,BUFFERS,TIMING OFF,FORMAT JSON) "+st.SQL, st.Args[0]...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			type node struct {
				Relation string  `json:"Relation Name"`
				Rows     float64 `json:"Actual Rows"`
				Loops    float64 `json:"Actual Loops"`
				Plans    []node
			}
			var plan []struct{ Plan node }
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			var visit func(node)
			visit = func(n node) {
				if n.Relation == "collections_members" {
					members += n.Rows * n.Loops
				}
				for _, child := range n.Plans {
					visit(child)
				}
			}
			visit(plan[0].Plan)
		}
		t.Logf("queued tab page plus exact total read %g member rows", members)
		if members == 0 || members > 120 {
			t.Errorf("expected bounded member probes for 40 queued collections, got %g rows", members)
		}
	}
	exec("UPDATE catalog_titles SET released_ts=900")
	exec("UPDATE catalog_titles SET released_ts=100 WHERE key=?", core.MovieKey(64))
	exec("DELETE FROM collections_members WHERE spec_id=1 AND pos=64")
	ids, total, err = selection.Page(ctx, nil, 30, 10)
	if err != nil || total != 39 || len(ids) != 9 || slices.Contains(ids, int64(1)) {
		t.Fatalf("last member released: ids %v, total %d: %v", ids, total, err)
	}
}
