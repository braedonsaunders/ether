package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// levelTestDB is a table with an old index and one that was built when it had 28 times as
// many rows, as SQLite's statistics of a library that grew tell it.
func levelTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`CREATE TABLE grown(key INTEGER PRIMARY KEY, type TEXT NOT NULL, year INTEGER NOT NULL)`,
		`CREATE INDEX grown_year ON grown(year)`,
		`CREATE INDEX grown_type_key ON grown(type, key)`,
		`CREATE INDEX grown_recent ON grown(year) WHERE year>2020`,
		`CREATE TABLE named(a TEXT, b TEXT, PRIMARY KEY(a,b)) WITHOUT ROWID`,
		`CREATE INDEX named_b ON named(b)`,
		`ANALYZE`,
		`DELETE FROM sqlite_stat1 WHERE tbl IN ('grown','named')`,
		`INSERT INTO sqlite_stat1 VALUES('grown','grown_year','138675 1084'),('grown','grown_recent','900 30'),
 ('grown','grown_type_key','3867599 966900 1'),('named','named_b','700 3 1'),('named','named','500 5 1')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return db
}

func queryPlan(t *testing.T, q queryer, query string, args ...any) string {
	t.Helper()
	rows, err := q.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, "; ")
}

func TestATableHasOneCountOfRows(t *testing.T) {
	db := levelTestDB(t)
	ctx := t.Context()
	if err := reloadOn(ctx, db); err != nil {
		t.Fatal(err)
	}
	const next = `SELECT key FROM grown WHERE (key)>(?) ORDER BY key LIMIT 1 OFFSET ?`
	if plan := queryPlan(t, db, next, 3000000405610001, 7); !strings.Contains(plan, "SCAN") {
		t.Fatalf("the next rows after a key are read by %q: the statistics mislead nobody here", plan)
	}
	if err := levelStatistics(ctx, db); err != nil {
		t.Fatal(err)
	}
	if plan := queryPlan(t, db, next, 3000000405610001, 7); !strings.Contains(plan, "INTEGER PRIMARY KEY") || strings.Contains(plan, "SCAN") {
		t.Errorf("the next rows after a key are read by %q", plan)
	}
	got := map[string]string{}
	rows, err := db.QueryContext(ctx, `SELECT idx, stat FROM sqlite_stat1 WHERE tbl IN ('grown','named')`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var idx, stat string
		if err := rows.Scan(&idx, &stat); err != nil {
			t.Fatal(err)
		}
		got[idx] = stat
	}
	rows.Close()
	for idx, want := range map[string]string{
		"grown_year": "3867599 30233 was=138675", "grown_type_key": "3867599 966900 1", "grown_recent": "900 30",
		"named": "700 7 1", "named_b": "700 3 1",
	} {
		if got[idx] != want {
			t.Errorf("%s has the statistics %q, want %q", idx, got[idx], want)
		}
	}
	if old, err := StatisticsLevelled(ctx, db, "grown"); err != nil || !old {
		t.Errorf("the statistics of the smaller table do not say so: %v", err)
	}
	if old, err := StatisticsLevelled(ctx, db, "named"); err != nil || old {
		t.Errorf("a small difference asks for a new analysis: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if wrote, err := levelRowCounts(ctx, tx, ""); err != nil || wrote {
		t.Errorf("the second look wrote again: %v", err)
	}
	tx.Rollback()
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50) INSERT INTO grown SELECT i,'movie',1990 FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := RefreshStatistics(ctx, db); err != nil {
		t.Fatal(err)
	}
	if old, err := StatisticsLevelled(ctx, db, "grown"); err != nil || old {
		t.Errorf("a full analysis left the old statistics: %v", err)
	}
}

func reloadOn(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `ANALYZE sqlite_schema`); err != nil {
		return err
	}
	return reloadStatistics(ctx, conn)
}

// An index that is built alone must not leave its table with two counts.
func TestAnIndexBuiltLaterLevelsItsTable(t *testing.T) {
	db := levelTestDB(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1000) INSERT INTO grown SELECT i,'movie',1990+i%30 FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE sqlite_stat1 SET stat='100 20' WHERE idx='grown_year'; UPDATE sqlite_stat1 SET stat='100 50 1' WHERE idx='grown_type_key'`); err != nil {
		t.Fatal(err)
	}
	if err := CreateIndexAnalyzed(ctx, db, "grown_type_year", `CREATE INDEX grown_type_year ON grown(type,year)`); err != nil {
		t.Fatal(err)
	}
	var counts int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT CAST(stat AS INTEGER)) FROM sqlite_stat1 WHERE tbl='grown' AND idx<>'grown_recent'`).Scan(&counts); err != nil || counts != 1 {
		t.Errorf("%d counts of the rows of one table (%v)", counts, err)
	}
}

// The statistics never decide how a chunk finds its next rows, whatever its key is.
func TestNextKeyRangeNamesTheOrder(t *testing.T) {
	db := levelTestDB(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `CREATE TABLE worded(id TEXT PRIMARY KEY, v INT); CREATE TABLE loose(v INT)`); err != nil {
		t.Fatal(err)
	}
	if err := reloadOn(ctx, db); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	chunk := context.WithValue(ctx, sqliteChunkKey{}, true)
	const some = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<25) INSERT INTO "
	for _, c := range []struct{ table, order, after, plan, rows, also string }{
		{"grown", "key", "(key)>(5)", "USING INTEGER PRIMARY KEY", some + "grown SELECT i,'movie',1990 FROM n", " AND type IN ('movie','episode')"},
		{"loose", "rowid", "(rowid)>(5)", "USING INTEGER PRIMARY KEY", some + "loose SELECT i FROM n", ""},
		{"named", "a,b", "(a,b)>('x','y')", "USING PRIMARY KEY", some + "named SELECT i%3,i FROM n", ""},
		{"worded", "id", "(id)>('x')", "sqlite_autoindex_worded_1", some + "worded SELECT 'w'||i,i FROM n", ""},
	} {
		named, err := KeyOrder(chunk, tx, c.table, strings.Split(c.order, ",")...)
		if err != nil || named == "" {
			t.Errorf("%s by %s: %q (%v)", c.table, c.order, named, err)
			continue
		}
		plan := queryPlan(t, tx, fmt.Sprintf("SELECT %s FROM %s%s WHERE %s ORDER BY %s LIMIT 1 OFFSET 7", c.order, c.table, named, c.after, c.order))
		if !strings.Contains(plan, c.plan) || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s by %s is read by %q", c.table, c.order, plan)
		}
		if _, err := tx.ExecContext(ctx, c.rows); err != nil {
			t.Fatal(err)
		}
		found := 0
		for cursor, last := "", false; !last; {
			r, err := NextKeyRange(chunk, tx, c.table, "x", c.order, cursor, 10)
			if err != nil {
				t.Fatalf("%s by %s: %v", c.table, c.order, err)
			}
			query := "SELECT COUNT(*) FROM " + c.table + " x WHERE " + r.Where + c.also
			if plan := queryPlan(t, tx, query, r.Args...); !r.Last && strings.Contains(plan, "SCAN") {
				t.Errorf("a chunk of %s is read by %q", c.table, plan)
			}
			var n int
			if err := tx.QueryRowContext(ctx, query, r.Args...).Scan(&n); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
			found, cursor, last = found+n, r.Next, r.Last
		}
		if found != 25 {
			t.Errorf("the chunks of %s hold %d of its 25 rows", c.table, found)
		}
		if named, err := KeyOrder(ctx, tx, c.table, strings.Split(c.order, ",")...); err != nil || named != "" {
			t.Errorf("outside SQLite's chunks %s is read with %q (%v)", c.table, named, err)
		}
	}
	if named, err := KeyOrder(chunk, tx, "grown", "year"); err != nil || named != "" {
		t.Errorf("an index that is not unique is named: %q (%v)", named, err)
	}
}
