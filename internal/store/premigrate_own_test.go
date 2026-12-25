package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// openVersion opens the database as a server of version does, with one more step of the
// schema than before.
func openVersion(t *testing.T, dir, version string, step int) *sql.DB {
	t.Helper()
	addMigrations(migration{component: "hold", version: step, registered: true,
		sql: fmt.Sprintf(`CREATE TABLE of_step_%d(id INTEGER PRIMARY KEY)`, step)})
	db, _, err := OpenWith(t.Context(), Options{DataDir: dir, OnlineUpgrade: true, DeferMigrationScan: true, DeferPlannerStats: true,
		Logger: quietLog(), Version: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// tablesOf lists the tables of the file at path alone, without a WAL beside it.
func tablesOf(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteFileURI(path)+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var check, tables string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("%s: %q, %v", filepath.Base(path), check, err)
	}
	if err := db.QueryRow(`SELECT COALESCE(group_concat(name, ' '),'') FROM (SELECT name FROM sqlite_schema WHERE name LIKE 'of_step_%' ORDER BY name)`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	return tables
}

// Two updates within a few days: the full check of the first has not run when the second
// comes. Each has a copy of its own, and the older one stays until the newer is whole.
func TestEachUpdateKeepsItsOwnSnapshot(t *testing.T) {
	dir, _ := holdLibrary(t)
	path := filepath.Join(dir, "ether.db")
	snap := path + PreMigrateSuffix
	db := openVersion(t, dir, "1.0", 2)
	if err := FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if got := ReadUpgradeSnapshot(path); got.Version != "1.0" || got.Bytes == 0 || got.Missing != "" || tablesOf(t, snap) != "" || !MigrationScanPending(path) {
		t.Fatalf("after the first update: %+v with %q", got, tablesOf(t, snap))
	}
	db.Close()

	db = openVersion(t, dir, "2.0", 3)
	if !UpgradeSnapshotPending(t.Context(), db) {
		t.Fatal("the second update makes no copy")
	}
	// Until the copy is whole the older one is there, and the file of the database is the
	// one from before the update, whatever is saved meanwhile.
	if _, err := db.ExecContext(t.Context(), `INSERT INTO of_step_3 VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if tablesOf(t, snap) != "" || tablesOf(t, path) != "of_step_2" {
		t.Fatalf("while it is copied: the older copy has %q, the file %q", tablesOf(t, snap), tablesOf(t, path))
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := FinishUpgradeSnapshot(stopped, db); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	db.Close()

	// As a server leaves it that is killed after the older copy had to make room: there is
	// no copy but half a one. The next start begins anew, from the same file, and never
	// takes the half for a whole. What was saved is still there.
	if err := os.Remove(snap); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap+".tmp", make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	db, _, err := OpenWith(t.Context(), Options{DataDir: dir, OnlineUpgrade: true, DeferMigrationScan: true, DeferPlannerStats: true, Logger: quietLog(), Version: "2.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !UpgradeSnapshotPending(t.Context(), db) || ReadUpgradeSnapshot(path).Bytes != 0 || tablesOf(t, path) != "of_step_2" {
		t.Fatal("after a stop in the middle the copy does not begin again")
	}
	if err := FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var saved int
	if err := db.QueryRow(`SELECT COUNT(*) FROM of_step_3`).Scan(&saved); err != nil || saved != 1 {
		t.Fatalf("%d saved rows, %v", saved, err)
	}
	if got := ReadUpgradeSnapshot(path); got.Version != "2.0" || tablesOf(t, snap) != "of_step_2" {
		t.Fatalf("after the second update: %+v with %q", got, tablesOf(t, snap))
	}
}

// An update that finds no room keeps the older copy, says so, and goes on. One that broke
// off keeps the copy from before it.
func TestUpdateWithoutRoomKeepsTheOlderSnapshot(t *testing.T) {
	dir, _ := holdLibrary(t)
	path := filepath.Join(dir, "ether.db")
	snap := path + PreMigrateSuffix
	db := openVersion(t, dir, "1.0", 2)
	if err := FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db = openVersion(t, dir, "2.0", 3)
	// The disk is full in the middle of the copy.
	gate := gateOfDB(t.Context(), db)
	fenced := gate.snapshot.Load()
	fenced.copyFile = func(tmp string) error {
		if err := os.WriteFile(tmp, make([]byte, 4096), 0o600); err != nil {
			return err
		}
		return fmt.Errorf("write a page: %w", errSnapshotSpace)
	}
	if err := FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	got := ReadUpgradeSnapshot(path)
	if got.Version != "1.0" || got.Missing != "2.0" || got.Reason != NoSnapshotSpace || tablesOf(t, snap) != "" || !MigrationScanPending(path) {
		t.Fatalf("without room: %+v", got)
	}
	if left, _ := filepath.Glob(snap + "*.tmp"); len(left) != 0 {
		t.Fatalf("half a copy is left: %v", left)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO of_step_3 VALUES (1)`); err != nil {
		t.Fatalf("the update does not go on: %v", err)
	}
	db.Close()

	db = openVersion(t, dir, "3.0", 4)
	if err := FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if got := ReadUpgradeSnapshot(path); got.Version != "3.0" || got.Missing != "" || tablesOf(t, snap) != "of_step_2 of_step_3" {
		t.Fatalf("with room again: %+v with %q", got, tablesOf(t, snap))
	}
	db.Close()

	if err := os.WriteFile(snap+preMigrateIncomplete, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	db = openVersion(t, dir, "4.0", 5)
	if UpgradeSnapshotPending(t.Context(), db) || ReadUpgradeSnapshot(path).Version != "3.0" {
		t.Fatal("the copy from before an update that broke off is replaced")
	}
}

// A start that is stopped while it copies has changed nothing: the older copy is not the
// one from before an update that broke off, and the next start makes its own.
func TestStoppedCopyIsNotABrokenUpdate(t *testing.T) {
	dir, _ := holdLibrary(t)
	path := filepath.Join(dir, "ether.db")
	snap := path + PreMigrateSuffix
	db := openVersion(t, dir, "1.0", 2)
	if err := FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	db.Close()
	addMigrations(migration{component: "hold", version: 3, registered: true, sql: `CREATE TABLE of_step_3(id INTEGER PRIMARY KEY)`})
	open := func(ctx context.Context, progress func(Progress)) (*sql.DB, error) {
		db, _, err := OpenWith(ctx, Options{DataDir: dir, DeferPlannerStats: true, DeferMigrationScan: true, Logger: quietLog(), Version: "2.0", Progress: progress})
		return db, err
	}
	stopped, stop := context.WithCancel(t.Context())
	defer stop()
	if db, err := open(stopped, func(p Progress) {
		if p.Stage == StageSnapshot {
			stop()
		}
	}); err == nil {
		db.Close()
		t.Fatal("the start was not stopped")
	}
	if got := ReadUpgradeSnapshot(path); got.Version != "1.0" || got.Missing != "" || !MigrationScanPending(path) || tablesOf(t, path) != "of_step_2" {
		t.Fatalf("after the stop: %+v", got)
	}
	db, err := open(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := ReadUpgradeSnapshot(path); got.Version != "2.0" || tablesOf(t, snap) != "of_step_2" {
		t.Fatalf("after the next start: %+v with %q", got, tablesOf(t, snap))
	}
}

// The older copy goes first only when that makes room.
func TestOlderSnapshotMakesRoom(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "ether.db") + PreMigrateSuffix
	if err := os.WriteFile(dst, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	_, now, err := withoutOlder(dst + ".none")(dir)
	if err != nil {
		t.Skip(err)
	}
	if _, then, _ := withoutOlder(dst)(dir); then-now < 1<<19 {
		t.Fatalf("%d bytes free with the older copy, %d without it", now, then)
	}
	note := filepath.Join(dir, "ether.db") + preMigrateMissing
	if err := os.WriteFile(note, []byte(`{"version":"2.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sweepPreMigrate(t.Context(), nil, filepath.Join(dir, "ether.db"), time.Now().Add(PreMigrateMaxAge+time.Hour))
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		t.Fatalf("the note stays: %v", err)
	}
}
