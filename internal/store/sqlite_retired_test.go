package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"modernc.org/sqlite"
)

func TestSQLiteRetiredDeleteRepairsMissingIndexEntry(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Keep the index's physical entry count correct, but put one row's
	// entry under the wrong key. Only the full check compares the keys.
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE postings_retired(id INTEGER PRIMARY KEY,v TEXT NOT NULL);
		INSERT INTO postings_retired VALUES(1,'a'),(2,'b'),(3,'c');
		CREATE INDEX retired_index ON postings_retired(CASE WHEN id=2 THEN 'x' ELSE v END);
		CREATE TABLE postings(id INTEGER PRIMARY KEY,v TEXT NOT NULL);
		INSERT INTO postings SELECT * FROM postings_retired NOT INDEXED;
		CREATE INDEX live_index ON postings(v);
		PRAGMA writable_schema=ON;
		UPDATE sqlite_schema SET sql='CREATE INDEX retired_index ON postings_retired(v)' WHERE name='retired_index';
		PRAGMA schema_version=99;
		PRAGMA writable_schema=OFF;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if res, err := QuickCheck(ctx, db); err != nil || !res.OK {
		t.Fatalf("quick check should miss the wrong index key: %+v, %v", res, err)
	}
	var finding string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&finding); err != nil || !strings.Contains(finding, "retired_index") {
		t.Fatalf("integrity check should name the damaged index: %q, %v", finding, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM postings_retired WHERE id=2`); !IsSQLiteIndexCorrupt(err) {
		t.Fatalf("unrepaired delete should report SQLITE_CORRUPT_INDEX: %v", err)
	}
	for _, commit := range []bool{false, true} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		result, err := DeleteRetiredSQLiteRows(ctx, tx, "postings_retired", nil, 2)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 2 {
			t.Fatalf("repaired delete: rows=%d err=%v", n, err)
		}
		if commit {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			break
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		var retired int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings_retired NOT INDEXED`).Scan(&retired); err != nil || retired != 3 {
			t.Fatalf("retirement changed rows after rollback: rows=%d err=%v", retired, err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM postings_retired WHERE id=2`); !IsSQLiteIndexCorrupt(err) {
			t.Fatalf("rolled-back repair should restore the index: %v", err)
		}
	}
	var live, indexed int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM postings),
		(SELECT COUNT(*) FROM postings INDEXED BY live_index WHERE v='b')`).Scan(&live, &indexed); err != nil || live != 3 || indexed != 1 {
		t.Fatalf("live table or its index changed: rows=%d indexed=%d err=%v", live, indexed, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&finding); err != nil || finding != "ok" {
		t.Fatalf("integrity after retiring damaged entries: %q, %v", finding, err)
	}
}

func TestSQLiteRetiredDeleteRepairsConstraintIndex(t *testing.T) {
	ctx := t.Context()
	var reversed atomic.Bool
	reversed.Store(true)
	// Construct an index whose existing keys are in a different order
	// than the declared collation expects on the next open.
	if err := sqlite.RegisterCollationUtf8("test_retired_order", func(a, b string) int {
		if reversed.Load() {
			return strings.Compare(b, a)
		}
		return strings.Compare(a, b)
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE postings_retired(id INTEGER PRIMARY KEY,v TEXT COLLATE test_retired_order UNIQUE);
		INSERT INTO postings_retired VALUES(1,'a'),(2,'b'),(3,'c'),(4,'d');`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reversed.Store(false)
	db, err = sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `DELETE FROM postings_retired WHERE id=1`); !IsSQLiteIndexCorrupt(err) {
		t.Fatalf("unrepaired constraint index should report SQLITE_CORRUPT_INDEX: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	result, err := DeleteRetiredSQLiteRows(ctx, tx, "postings_retired", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 2 {
		t.Fatalf("repaired constraint delete: rows=%d err=%v", n, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var finding string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&finding); err != nil || finding != "ok" {
		t.Fatalf("integrity after rebuilding constraint index: %q, %v", finding, err)
	}
}
