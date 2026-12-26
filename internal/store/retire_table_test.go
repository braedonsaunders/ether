package store

import (
	"context"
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
	var ok string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatal(ok, err)
	}
}
