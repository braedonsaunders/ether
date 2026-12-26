package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// FTS5 removes the pieces it has merged by a range of rows. With statistics from when
// the table was empty SQLite read all of it for each piece.
func TestSearchTablesHaveNoStatistics(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ether.db")
	check := func(when string, db *sql.DB) {
		t.Helper()
		var id, parent, unused, recorded int
		var plan string
		if err := db.QueryRow(`EXPLAIN QUERY PLAN DELETE FROM search_statistics_test_data WHERE id>=? AND id<=?`, 1, 2).Scan(&id, &parent, &unused, &plan); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_stat1 WHERE tbl IN (` + searchInnerTables + `)`).Scan(&recorded); err != nil {
			t.Fatal(err)
		}
		if recorded != 0 || !strings.HasPrefix(plan, "SEARCH") {
			t.Errorf("%s: %d numbers for search tables, %s", when, recorded, plan)
		}
	}
	exec := func(db *sql.DB, statement string) {
		t.Helper()
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}

	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	exec(db, `CREATE VIRTUAL TABLE search_statistics_test USING fts5(body)`)
	exec(db, `INSERT INTO search_statistics_test(body) VALUES('one'),('two')`)
	check("a new database", db)
	if _, err := RefreshStatistics(ctx, db); err != nil {
		t.Fatal(err)
	}
	check("after a refresh", db)
	if err := Upkeep(ctx, db); err != nil {
		t.Fatal(err)
	}
	check("after the daily upkeep", db)

	// As the first start of every database left it.
	exec(db, `ANALYZE`)
	other, err := sql.Open("sqlite", sqliteFileURI(path)+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.SetMaxOpenConns(1)
	exec(other, `SELECT 1 FROM search_statistics_test`)
	if err := forgetSearchStatistics(ctx, db); err != nil {
		t.Fatal(err)
	}
	check("the connection that removed them", db)
	check("one that was open before", other)

	exec(db, `ANALYZE`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenPath(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check("the next start", db)
}
