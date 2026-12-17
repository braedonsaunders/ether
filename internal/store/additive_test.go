package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAdditiveSnapshotAndOfflineDowngrade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE premig_t(v TEXT); INSERT INTO premig_t VALUES('before')`)
	steps := []migration{
		{component: "rollback_example", version: 1,
			sql: `ALTER TABLE premig_t ADD COLUMN extra INTEGER NOT NULL DEFAULT 0;
				CREATE INDEX premig_extra ON premig_t(extra);`,
			additions: []SQLiteAddition{AddedColumn("premig_t", "extra"), AddedIndex("premig_extra")}},
		{component: "rollback_example", version: 2,
			sql: `CREATE TABLE premig_rollup(v TEXT);
				INSERT INTO premig_rollup SELECT v FROM premig_t;
				CREATE TRIGGER premig_append AFTER INSERT ON premig_t BEGIN INSERT INTO premig_rollup VALUES(NEW.v); END;`,
			additions: []SQLiteAddition{AddedTable("premig_rollup"), AddedTrigger("premig_append")}},
		{component: "rollback_example", version: 3, sql: "SELECT 1", additions: []SQLiteAddition{}},
	}
	files := []SnapshotFile{{Name: "config.json", Data: []byte("original")}}
	if full, err := snapshotBeforeMigrate(ctx, db, path, steps, files, nil); err != nil || full {
		t.Fatalf("full=%v err=%v", full, err)
	}
	if _, err := os.Stat(path + PreMigrateSuffix); !os.IsNotExist(err) {
		t.Fatalf("unexpected full snapshot: %v", err)
	}
	dirs, err := os.ReadDir(path + additiveSuffix)
	if err != nil || len(dirs) != 1 {
		t.Fatalf("rollback batches=%d: %v", len(dirs), err)
	}
	dir := filepath.Join(path+additiveSuffix, dirs[0].Name())
	read := func(name string) string {
		t.Helper()
		file := filepath.Join(dir, name)
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0600 {
				t.Fatalf("permissions on %s: %v", name, err)
			}
		}
		return string(data)
	}
	if read("files/config.json") != "original" {
		t.Fatal("lost upgrade companion")
	}
	undo := read("rollback.sql")
	if !strings.Contains(undo, "rollback_example/3") {
		t.Fatal("missing no-op ledger entry")
	}
	apply := func(ms []migration) {
		t.Helper()
		if err := migrateSQLiteSteps(ctx, db, nil, nil, ms); err != nil {
			t.Fatal(err)
		}
	}
	apply(steps[:1])
	if _, err := db.ExecContext(ctx, undo); err == nil {
		t.Fatal("full rollback accepted a partial upgrade")
	}
	exec(read("undo-0003.sql"))
	apply(steps)
	if err := deferMigrationScan(ctx, db, path); err != nil || !MigrationScanPending(path) {
		t.Fatalf("missing deferred integrity check: %v", err)
	}
	exec("INSERT INTO premig_t(v) VALUES('after')")
	exec(undo)
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM premig_t WHERE v IN ('before','after')").Scan(&n); err != nil || n != 2 {
		t.Fatalf("lost original table data: %d %v", n, err)
	}
	if _, err := db.ExecContext(ctx, undo); err == nil {
		t.Fatal("rollback replay succeeded")
	}
	apply(steps)
	later := time.Now().Add(PreMigrateMaxAge + time.Hour)
	sweepPreMigrate(ctx, nil, path, later)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("premature marker retirement", err)
	}
	finishMigrationScan(path)
	sweepPreMigrate(ctx, nil, path, later)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("marker not retired: %v", err)
	}
}

func TestMixedOrCustomSQLiteBatchKeepsImage(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "CREATE TABLE premig_t(v TEXT); INSERT INTO premig_t VALUES('before')"); err != nil {
		t.Fatal(err)
	}
	add := migration{component: "rollback_example", version: 1, sql: "CREATE TABLE example(v TEXT)", additions: []SQLiteAddition{AddedTable("example")}}
	for _, other := range []migration{
		{component: "rollback_example", version: 2, sql: "CREATE TABLE also_new(v TEXT)"},
		{component: "rollback_example", version: 2, sql: "DELETE FROM premig_t"},
		{component: "rollback_example", version: 2, additions: []SQLiteAddition{}, sqliteApply: func(context.Context, *sql.Tx) error { return nil }},
	} {
		if full, err := snapshotBeforeMigrate(ctx, db, path, []migration{add, other}, nil, nil); err != nil || !full {
			t.Fatalf("full=%v err=%v", full, err)
		}
		if got := snapshotValue(t, path+PreMigrateSuffix); got != "before" {
			t.Fatalf("snapshot value %q", got)
		}
		finishPreMigrate(path)
	}
}
