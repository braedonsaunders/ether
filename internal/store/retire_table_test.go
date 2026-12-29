package store

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// What an earlier version built goes for good, whatever kind of table it is, and no turn
// drops a large one. After every single turn that version finds all of it, or none of its
// names taken: it can build it again while the old rows are still being deleted.
func TestRetiredTablesGoInTurns(t *testing.T) {
	ctx := t.Context()
	db, err := OpenPath(ctx, t.TempDir()+"/ether.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := Retired{Tables: []string{"of_a_beta", "of_a_beta_words", "of_a_beta_by_key"}, Steps: []string{"of_a_beta", "retire_test_kept/3"}}
	regMu.Lock()
	saved := retirements
	retirements = []Retired{r}
	regMu.Unlock()
	t.Cleanup(func() { regMu.Lock(); retirements = saved; regMu.Unlock() })
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const (
		rows  = 3 * swapBatch
		build = `CREATE TABLE of_a_beta(id INTEGER PRIMARY KEY, name TEXT UNIQUE);
CREATE INDEX of_a_beta_name ON of_a_beta(name,id);
CREATE TABLE of_a_beta_by_key(a INTEGER, "b c" TEXT, PRIMARY KEY(a,"b c")) WITHOUT ROWID;
CREATE VIRTUAL TABLE of_a_beta_words USING fts5(name);
CREATE TRIGGER of_a_beta_kept AFTER INSERT ON its_source BEGIN
 INSERT INTO of_a_beta(name) VALUES(new.name); INSERT INTO of_a_beta_by_key VALUES(new.id/7,new.name); INSERT INTO of_a_beta_words VALUES(new.name); END;
INSERT INTO schema_migrations VALUES('of_a_beta',1),('of_a_beta',2),('retire_test_kept',2),('retire_test_kept',3);`
	)
	exec(`CREATE TABLE its_source(id INTEGER PRIMARY KEY, name TEXT)`)
	for back := range 2 {
		exec(build)
		exec(`INSERT INTO its_source(name) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<15000) SELECT 'name '||i||' of ` + string(rune('a'+back)) + `' FROM n`)
		if err := resumeRetired(ctx, db); err != nil {
			t.Fatal(err)
		}
		parts := func() int {
			return count(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'of\_a\_beta%' ESCAPE '\' AND name NOT LIKE '%\_swap\_retired%' ESCAPE '\' AND name NOT LIKE '%\_\_swap' ESCAPE '\'`)
		}
		turns, gone, whole := 0, false, parts()
		after := func() error {
			turns++
			left := parts()
			records := count(`SELECT COUNT(*) FROM schema_migrations WHERE component='of_a_beta' OR component='retire_test_kept' AND version=3`)
			switch {
			case records == 3 && left == whole && !gone:
			case records == 0 && left == 0:
				if !gone && back == 0 {
					exec(`INSERT INTO its_source(name) VALUES('nobody follows')`)
				}
				gone = true
			default:
				t.Errorf("after turn %d %d of its parts are there and %d records", turns, left, records)
			}
			return nil
		}
		if err := DrainOnlineWork(WithOnlineTurn(context.WithoutCancel(ctx), after), db); err != nil {
			t.Fatal(err)
		}
		if n := count(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE '%of\_a\_beta%' ESCAPE '\'`); n != 0 {
			t.Errorf("%d of its parts are left", n)
		}
		if count(`SELECT COUNT(*) FROM schema_migrations WHERE component='retire_test_kept'`) != 1 {
			t.Error("the record of a step that stays is gone")
		}
		exec(`DELETE FROM schema_migrations WHERE component='retire_test_kept'`)
		if turns < 8 {
			t.Errorf("%d rows went in %d turns", 3*rows, turns)
		}
	}
	// There and back again before the first rows are deleted: each time it goes at once.
	for range 3 {
		exec(build)
		exec(`INSERT INTO its_source(name) VALUES('one')`)
		if _, err := r.turn(ctx, db); err != nil {
			t.Fatal(err)
		}
		exec(`DELETE FROM schema_migrations WHERE component='retire_test_kept'`)
	}
	if err := DrainOnlineWork(context.WithoutCancel(ctx), db); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE '%of\_a\_beta%' ESCAPE '\'`); n != 0 {
		t.Errorf("%d parts of the last three times are left", n)
	}
	var ok string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatal(ok, err)
	}
}

// A large table on its way out, of a beta or the old one of a rebuild, stays as it is, and
// nothing waits for it: not the upgrade, not the return of space, not the next start. A
// small one goes. A table can be rebuilt again beside its old one.
func TestALargeTableOnItsWayOutStays(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := openOnline(path)
	if err != nil {
		t.Fatal(err)
	}
	// The first is large by its rows, the second by what they spill into other pages, the
	// third by its index alone.
	if _, err := db.ExecContext(ctx, `CREATE TABLE rows_swap_retired(id INTEGER PRIMARY KEY, a TEXT, b BLOB); CREATE INDEX rows_a__swap ON rows_swap_retired(a);
CREATE TABLE spilled_swap_retired(id INTEGER PRIMARY KEY, b BLOB);
CREATE TABLE indexed_swap_retired(id INTEGER PRIMARY KEY, a BLOB); CREATE INDEX indexed_a__retired ON indexed_swap_retired(a,a,a,a,a,a,a,a,a,a,a,a,a,a,a,a,a,a,a,a);
CREATE TABLE small_swap_retired(id INTEGER PRIMARY KEY, a TEXT); CREATE INDEX small_a__swap ON small_swap_retired(a);
CREATE TABLE rows(id INTEGER PRIMARY KEY, a TEXT); CREATE INDEX rows_a ON rows(a);
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) INSERT INTO rows_swap_retired SELECT i,'name '||i,zeroblob(3000) FROM n;
INSERT INTO spilled_swap_retired VALUES(1,zeroblob(60000000));
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) INSERT INTO indexed_swap_retired SELECT i,zeroblob(150) FROM n;
INSERT INTO small_swap_retired SELECT id,a FROM rows_swap_retired; INSERT INTO rows SELECT id,a FROM rows_swap_retired`); err != nil {
		t.Fatal(err)
	}
	large := map[string]int{"rows_swap_retired": 20000, "spilled_swap_retired": 1, "indexed_swap_retired": 20000}
	untouched := func(when string) {
		t.Helper()
		for table, want := range large {
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != want {
				t.Errorf("%s %s has %d rows of %d, %v", when, table, n, want, err)
			}
		}
		if n := onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE '%small%'`); n != 0 {
			t.Errorf("%s %d parts of the small one are left", when, n)
		}
		if pending, err := UpgradeCopiesPending(ctx, db); err != nil || pending {
			t.Errorf("%s something waits for them: %t, %v", when, pending, err)
		}
	}
	for start := range 2 {
		if start == 1 {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if db, err = openOnline(path); err != nil {
				t.Fatal(err)
			}
		} else if pending, err := UpgradeCopiesPending(ctx, db); err != nil || !pending {
			t.Errorf("nothing waits for the small one: %v", err)
		}
		if err := resumeSwaps(ctx, db); err != nil {
			t.Fatal(err)
		}
		drainOnline(t, db, nil) // as a server does, and it ends
		untouched(fmt.Sprintf("after start %d", start+1))
	}
	defer db.Close()

	g := gateOfDB(ctx, db)
	SwapEveryTable(ctx, db)
	for turn, built := 0, false; !built; turn++ {
		if built, err = g.swapTurn(ctx, db, "rows", &SQLiteIndex{Name: "rows_new", DDL: `CREATE INDEX rows_new ON rows(a,id)`}); err != nil || turn > 1000 {
			t.Fatalf("turn %d: %v", turn, err)
		}
	}
	// A copy of it that was given up is the second large one.
	if _, err := db.ExecContext(ctx, `CREATE TABLE rows_swap_swap_retired(id INTEGER PRIMARY KEY, b BLOB);
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) INSERT INTO rows_swap_swap_retired SELECT i,zeroblob(3000) FROM n`); err != nil {
		t.Fatal(err)
	}
	if err := resumeSwaps(ctx, db); err != nil {
		t.Fatal(err)
	}
	drainOnline(t, db, nil)
	large["rows_2_swap_retired"] = large["rows_swap_retired"]
	delete(large, "rows_swap_retired")
	untouched("after a rebuild beside it")
	var indexes string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(name) FROM (SELECT name FROM sqlite_schema WHERE type='index' AND tbl_name='rows' ORDER BY name)`).Scan(&indexes); err != nil || indexes != "rows_a,rows_new" {
		t.Errorf("the rebuilt table has %s, %v", indexes, err)
	}
	if n := onlineCount(t, db, `SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('rows_swap_retired','rows_swap_swap_retired')`); n != 0 {
		t.Error("the small old table of the rebuild is left, or a second large one")
	}
	var ok string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&ok); err != nil || !strings.EqualFold(ok, "ok") {
		t.Fatal(ok, err)
	}
}
