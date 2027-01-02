package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/livestat"
	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestUpgradeSpaceCheckpointRequiresThePhysicalMainFileToShrink(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL;
		PRAGMA user_version=39; CREATE TABLE kept(id INTEGER PRIMARY KEY); INSERT INTO kept VALUES(1);
		CREATE TABLE abandoned(payload BLOB);
		INSERT INTO abandoned VALUES(zeroblob(65536)); DROP TABLE abandoned;`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := livestat.Size(path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a VFS that copied all WAL frames but retained the tail.
	// Only extend a stopped, disposable file, never an open SQLite file.
	if err := os.Truncate(path, want+4*4096); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if complete, err := CheckpointUpgradeSpace(ctx, db, path); err != nil || complete {
		t.Fatalf("oversized main file marked complete=%v, err=%v", complete, err)
	}
	if err := retrySQLiteMainFileTruncation(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	if complete, err := CheckpointUpgradeSpace(ctx, db, path); err != nil || !complete {
		var busy, log, copied int
		_ = db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(NOOP)`).Scan(&busy, &log, &copied)
		var pages, free int64
		_ = db.QueryRowContext(ctx, `SELECT page_count,freelist_count FROM pragma_page_count(),pragma_freelist_count()`).Scan(&pages, &free)
		size, _ := livestat.Size(path)
		wal, _ := os.ReadFile(path + "-wal")
		var walPages uint32
		if len(wal) >= 40 {
			walPages = binary.BigEndian.Uint32(wal[36:40])
		}
		t.Fatalf("reissued checkpoint complete=%v err=%v physical=%d expected=%d pages=%d freelist=%d WAL busy=%d log=%d copied=%d commitPages=%d",
			complete, err, size, want, pages, free, busy, log, copied, walPages)
	}
	var version, rows int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 39 {
		t.Fatalf("version after reissuing the checkpoint = %d, err=%v", version, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kept`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("live rows after reissuing the checkpoint = %d, err=%v", rows, err)
	}
	if after, err := livestat.Size(path); err != nil || after >= want {
		t.Fatalf("physical size = %d, want less than %d, err=%v", after, want, err)
	} else {
		t.Logf("physical file shrank from %d to %d bytes after another incremental step", want+4*4096, after)
	}
}

func TestCompactSpaceBudgetForLargeDatabase(t *testing.T) {
	// Most of the file is free, as an upgrade leaves it. Only the 6 GB in use
	// are copied.
	const size, used = 31 << 30, 6 << 30
	const oneCopy = used + 256<<20
	for _, tc := range []struct {
		name                string
		shared, incremental bool
		diskFree, tempFree  int64
		wantDisk, wantTemp  int64
		wantBlocked         string
	}{
		{
			name: "shared volume cannot fund both copies", shared: true,
			diskFree: 12 << 30, tempFree: 12 << 30, wantDisk: 2 * oneCopy, wantBlocked: "disk",
		},
		{
			name: "shared volume can fund both copies", shared: true,
			diskFree: 2 * oneCopy, tempFree: 2 * oneCopy, wantDisk: 2 * oneCopy,
		},
		{
			name: "lower shared volume measurement is one byte short", shared: true,
			diskFree: 2 * oneCopy, tempFree: 2*oneCopy - 1, wantDisk: 2 * oneCopy, wantBlocked: "disk",
		},
		{
			name:     "separate volumes fund one copy each",
			diskFree: oneCopy, tempFree: oneCopy, wantDisk: oneCopy, wantTemp: oneCopy,
		},
		{
			name:     "separate temp volume is short",
			diskFree: 2 * oneCopy, tempFree: oneCopy - 1, wantDisk: oneCopy, wantTemp: oneCopy, wantBlocked: "temp",
		},
		{
			name:     "database volume is short",
			diskFree: oneCopy - 1, tempFree: 2 * oneCopy, wantDisk: oneCopy, wantTemp: oneCopy, wantBlocked: "disk",
		},
		{
			name: "once converted compaction stays unnecessary", shared: true, incremental: true,
			diskFree: 2 * oneCopy, tempFree: 2 * oneCopy, wantDisk: 2 * oneCopy, wantBlocked: "incremental",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := CompactPlan{
				DatabaseBytes: size, ReclaimableBytes: size - used, Incremental: tc.incremental,
				DiskFreeBytes: tc.diskFree, TempFreeBytes: tc.tempFree,
			}
			plan.checkSpace(tc.shared)
			if plan.NeedBytes != tc.wantDisk || plan.TempNeedBytes != tc.wantTemp ||
				plan.Blocked != tc.wantBlocked || plan.Ready != (tc.wantBlocked == "") {
				t.Fatalf("plan %+v, want disk=%d temp=%d blocked=%q", plan, tc.wantDisk, tc.wantTemp, tc.wantBlocked)
			}
		})
	}
}

func TestPlanCompactMeasuresSelectedSQLiteVolume(t *testing.T) {
	dbDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqliteFileURI(filepath.Join(dbDir, "ether.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE keep(id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	tempDir, err := compactTempDir("")
	if err != nil {
		t.Fatal(err)
	}
	probeErr := errors.New("volume probe failed")
	for _, tc := range []struct {
		name, failed      string
		shared, wantReady bool
	}{
		{name: "distinct volumes", wantReady: true},
		{name: "shared volume", shared: true},
		{name: "database measurement error", failed: "database volume"},
		{name: "temp measurement error", failed: "temporary volume"},
		{name: "identity error with successful measurements", failed: "compare SQLite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var measured []string
			usage := func(dir string) (int64, int64, error) {
				measured = append(measured, dir)
				if len(measured) == 1 && tc.failed == "database volume" || len(measured) == 2 && tc.failed == "temporary volume" {
					return 0, 0, probeErr
				}
				return 1 << 30, 400 << 20, nil
			}
			var compared bool
			identity := func(disk, temp string) (bool, error) {
				compared = true
				if disk != dbDir || temp != tempDir {
					t.Fatalf("compared %q and %q, want %q and %q", disk, temp, dbDir, tempDir)
				}
				if tc.failed == "compare SQLite" {
					return false, probeErr
				}
				return tc.shared, nil
			}
			plan, err := planCompact(t.Context(), db, usage, identity)
			if tc.failed == "" {
				if err != nil || plan.Ready != tc.wantReady || tc.shared && plan.Blocked != "disk" {
					t.Fatalf("plan %+v, err %v, want ready=%v", plan, err, tc.wantReady)
				}
			} else if !errors.Is(err, probeErr) || !strings.Contains(err.Error(), tc.failed) || plan.Ready {
				t.Fatalf("plan %+v, err %v, want %s error and no admission", plan, err, tc.failed)
			}
			wantMeasured := []string{dbDir, tempDir}
			if tc.failed == "database volume" {
				wantMeasured = wantMeasured[:1]
			}
			if !slices.Equal(measured, wantMeasured) || compared != (tc.failed == "" || tc.failed == "compare SQLite") {
				t.Fatalf("measured %v, want %v, compared=%v", measured, wantMeasured, compared)
			}
		})
	}
}

// Open a disposable database via the same public C API the driver uses.
// Its file control supplies the VFS answer without accessing driver internals.
func sqliteVFSTempFilename(t *testing.T, dbPath string) func() string {
	t.Helper()
	tls := libc.NewTLS()
	t.Cleanup(tls.Close)
	path, err := libc.CString(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer libc.Xfree(tls, path)
	out := libc.Xcalloc(tls, 1, 8)
	if out == 0 {
		t.Fatal("allocate SQLite output pointer")
	}
	t.Cleanup(func() { libc.Xfree(tls, out) })
	rc := sqlite3.Xsqlite3_open_v2(tls, path, out, sqlite3.SQLITE_OPEN_READWRITE|sqlite3.SQLITE_OPEN_CREATE, 0)
	handle := libc.AtomicLoadPUintptr(out)
	if handle != 0 {
		t.Cleanup(func() { sqlite3.Xsqlite3_close_v2(tls, handle) })
	}
	if rc != sqlite3.SQLITE_OK {
		t.Fatalf("SQLite open %q returned %d", dbPath, rc)
	}
	return func() string {
		t.Helper()
		libc.AtomicStorePUintptr(out, 0)
		rc := sqlite3.Xsqlite3_file_control(tls, handle, 0, sqlite3.SQLITE_FCNTL_TEMPFILENAME, out)
		name := libc.AtomicLoadPUintptr(out)
		if name != 0 {
			defer sqlite3.Xsqlite3_free(tls, name)
		}
		if rc != sqlite3.SQLITE_OK || name == 0 {
			t.Fatalf("SQLite temp filename returned %d", rc)
		}
		return libc.GoString(name)
	}
}

// A database created before incremental vacuum converts once, when asked, and then
// hands freed pages back to the filesystem, keeping its rows.
func TestConvertAutoVacuumThenReleaseFreePages(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ether.db")
	old, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.ExecContext(ctx, `CREATE TABLE space_test_t(id INTEGER PRIMARY KEY, v BLOB); WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<4000) INSERT INTO space_test_t SELECT i, randomblob(4000) FROM n`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pragma := func(name string) int64 {
		var v int64
		if err := db.QueryRowContext(ctx, `PRAGMA `+name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if pragma("auto_vacuum") != 0 {
		t.Fatal("an existing database must not convert on an ordinary open")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM space_test_t WHERE id>3500`); err != nil {
		t.Fatal(err)
	}
	legacyPages := pragma("page_count")
	if freed, err := ReleaseFreePages(ctx, db); err != nil || freed != 0 || pragma("page_count") != legacyPages {
		t.Fatalf("legacy release returned %d pages, err %v", freed, err)
	}
	plan, err := Compact(ctx, db)
	if err != nil || !plan.Incremental || plan.Ready {
		t.Fatalf("compact: %+v %v", plan, err)
	}
	if _, err := Compact(ctx, db); !errors.Is(err, ErrCompactBlocked) {
		t.Fatalf("second compact: %v", err)
	}
	if pragma("auto_vacuum") != autoVacuumIncremental {
		t.Fatalf("auto_vacuum = %d after conversion", pragma("auto_vacuum"))
	}
	if after := pragma("page_count"); after >= legacyPages {
		t.Fatalf("legacy conversion did not shrink the database: %d to %d pages", legacyPages, after)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM space_test_t WHERE id>1000`); err != nil {
		t.Fatal(err)
	}
	before := pragma("page_count")
	n, err := ReleaseFreePages(ctx, db)
	if err != nil || n == 0 {
		t.Fatalf("released %d pages, err %v", n, err)
	}
	if free := pragma("freelist_count"); free > vacuumSlackPages {
		t.Fatalf("freelist %d after release", free)
	}
	if after := pragma("page_count"); after > before-n { // pointer-map pages go too
		t.Fatalf("page_count %d -> %d, released %d", before, after, n)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_test_t`).Scan(&rows); err != nil || rows != 1000 {
		t.Fatalf("rows %d err %v", rows, err)
	}
}

// Giving space back stands in the queue of the writers, reads what it needs before its
// turn, and holds on for a short time only.
func TestReleaseFreePagesWaitsForItsTurn(t *testing.T) {
	ctx := t.Context()
	db, err := OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pragma := func(name string) (v int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `PRAGMA `+name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	// Rows of four sizes, with an index and long ones: every kind of page.
	if _, err := db.ExecContext(ctx, `CREATE TABLE space_test_t(id INTEGER PRIMARY KEY, name TEXT, v BLOB); CREATE INDEX space_test_n ON space_test_t(name);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<6000) INSERT INTO space_test_t SELECT i, hex(randomblob(40)), randomblob(CASE i%4 WHEN 0 THEN 100 WHEN 1 THEN 3000 WHEN 2 THEN 9000 ELSE 14000 END) FROM n;
		DELETE FROM space_test_t WHERE id%3<>0;`); err != nil {
		t.Fatal(err)
	}
	var sum int64
	content := `SELECT COUNT(*)*1000000+SUM(length(v)) FROM space_test_t`
	if err := db.QueryRowContext(ctx, content).Scan(&sum); err != nil {
		t.Fatal(err)
	}

	// The pages in use at the end of the file, as dbstat knows them.
	for _, step := range []int64{8, 900, pragma("page_count")} {
		reader := vacuumReader{db: db}
		if ready := reader.read(ctx, step, time.Hour); ready != step {
			t.Fatalf("read ahead for %d of %d pages", ready, step)
		}
		var used []int64
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT pageno FROM dbstat WHERE pageno>? ORDER BY pageno DESC`, max(pragma("page_count")-step, 2))
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var n int64
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			used = append(used, n)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(reader.moved, used) {
			t.Fatalf("of the last %d pages %d are in use, it read %d ahead", step, len(used), len(reader.moved))
		}
	}

	gate := gateOfDB(ctx, db)
	if err := gate.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	free := pragma("freelist_count")
	done := make(chan error, 1)
	go func() {
		_, err := ReleaseFreePages(ctx, db)
		done <- err
	}()
	waiting := func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.background.Len() > 0
	}
	for !waiting() {
		select {
		case err := <-done:
			t.Fatalf("it did not wait for the writer whose turn it is, %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	if now := pragma("freelist_count"); now != free {
		t.Fatalf("%d of %d free pages went back in somebody else's turn", free-now, free)
	}
	gate.release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var after int64
	var state string
	if err := db.QueryRowContext(ctx, content).Scan(&after); err != nil || after != sum || pragma("freelist_count") > vacuumSlackPages {
		t.Fatalf("content %d, was %d; %d pages free, %v", after, sum, pragma("freelist_count"), err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&state); err != nil || state != "ok" {
		t.Fatal(state, err)
	}
}

func TestUpgradeSpaceCheckpointRearmsWithoutFreePages(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL;
		CREATE TABLE kept(id INTEGER PRIMARY KEY); INSERT INTO kept VALUES(17);`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := livestat.Size(path)
	if err != nil {
		t.Fatal(err)
	}
	// Model the physical tail a Windows mapping left behind. The logical
	// database and its schema are fully checkpointed with no free pages.
	if err := os.Truncate(path, want+4*4096); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	if size, err := livestat.Size(path); err != nil || size == want {
		t.Fatalf("a checkpoint unexpectedly removed the oversized tail: size=%d err=%v", size, err)
	}
	var free int64
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil || free != 0 {
		t.Fatalf("fixture must have zero free pages: pages=%d err=%v", free, err)
	}

	if err := retrySQLiteMainFileTruncation(ctx, db, free); err != nil {
		t.Fatal(err)
	}
	if complete, err := CheckpointUpgradeSpace(ctx, db, path); err != nil || !complete {
		t.Fatalf("zero-free-page checkpoint: complete=%v err=%v", complete, err)
	}
	if size, err := livestat.Size(path); err != nil || size != want {
		t.Fatalf("reclaimed main file: size=%d want=%d err=%v", size, want, err)
	}
	var id, scratchTables int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM kept`).Scan(&id); err != nil || id != 17 {
		t.Fatalf("the original row changed: id=%d err=%v", id, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='__ether_upgrade_reclaim_page'`).Scan(&scratchTables); err != nil || scratchTables != 0 {
		t.Fatalf("scratch page left a schema object: tables=%d err=%v", scratchTables, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil || free != 0 {
		t.Fatalf("scratch page left free pages: pages=%d err=%v", free, err)
	}
	t.Logf("checkpoint shrank %d to %d bytes with zero free pages and no other writes", want+4*4096, want)
}

func TestUpgradeSpaceThrottlesScratchRearms(t *testing.T) {
	var gate writeGate
	now := time.Now()
	if !gate.allowUpgradeScratch(now) {
		t.Fatal("the first scratch attempt must be immediate")
	}
	if gate.allowUpgradeScratch(now.Add(walCheckpointInterval)) ||
		gate.allowUpgradeScratch(now.Add(onlineRetryCap-time.Nanosecond)) {
		t.Fatal("the scratch transaction retried before the maintenance interval")
	}
	if !gate.allowUpgradeScratch(now.Add(onlineRetryCap)) {
		t.Fatal("the scratch transaction could not retry at the interval boundary")
	}
}

// A step of the giving back ends when a person asks, or when it has held the writer long
// enough, and not only when all its pages are done. Two of them took 1.3 and 3.5 s on a disk
// that another program kept busy. What it has done by then stays done.
func TestReleaseFreePagesStepEndsEarly(t *testing.T) {
	ctx := t.Context()
	db, err := OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE space_test_t(id INTEGER PRIMARY KEY, v BLOB);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<900) INSERT INTO space_test_t SELECT i, randomblob(3000) FROM n;
		DELETE FROM space_test_t WHERE id%3<>0;`); err != nil {
		t.Fatal(err)
	}
	free := func() (n int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, tc := range []struct{ step, looks, want int64 }{{100, 1, vacuumLookPages}, {100, 3, 3 * vacuumLookPages}, {10, 99, 10}} {
		before, looks, done := free(), int64(0), int64(0)
		if err := RunChunkTx(ctx, db, func(tx *sql.Tx) error {
			var err error
			done, err = vacuumStep(ctx, tx, tc.step, func() bool { looks++; return looks >= tc.looks })
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if went := before - free(); done != tc.want || went != tc.want {
			t.Errorf("a step of %d pages that is told to end at look %d says %d and returned %d, want %d", tc.step, tc.looks, done, went, tc.want)
		}
	}
	var state string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&state); err != nil || state != "ok" {
		t.Fatal(state, err)
	}
}

// Between two questions of an open app nobody asks, and yet somebody is there.
func TestPeopleAreThereAfterTheirLastRequest(t *testing.T) {
	now := time.Now()
	g, clients := &writeGate{}, &CatalogueReadGate{}
	there := func() bool { return g.peopleThere(now, vacuumThere) }
	if there() {
		t.Error("somebody is there although nobody can tell")
	}
	g.clients.Store(clients)
	answered := clients.ClientRequest()
	if !there() || !g.clientBusy() {
		t.Error("a request is not seen while it runs")
	}
	answered()
	if !there() || g.clientBusy() {
		t.Error("a request that was answered just now does not count")
	}
	clients.lastClient.Store(now.Add(-2 * time.Hour).UnixNano())
	if there() {
		t.Error("a request of two hours ago still counts")
	}
	watching := func() bool { return true }
	g.watching.Store(&watching)
	if !there() {
		t.Error("somebody who watches does not count")
	}
	g.watching.Store(nil)
	last := now.Add(-time.Second)
	saves := func() (time.Time, int) { return last, 0 }
	g.saves.Store(&saves)
	if !there() {
		t.Error("somebody who just saved something does not count")
	}
	last = time.Time{}
	if there() {
		t.Error("somebody who saved nothing for long still counts")
	}
}

// reckonedDisk is a file with free pages on a disk of which is known how long each
// thing takes, and an hour of its own.
type reckonedDisk struct {
	read, write time.Duration // of what one page needs, before and while the writer is held
	listPages   int64
	there       bool
	refuses     int // every which try at the writer is refused, 0 none

	clock, longest, longestRest time.Duration
	begun                       []time.Duration // the steps
	given, tries                int64
}

func (d *reckonedDisk) free(context.Context) (int64, error) {
	if d.clock >= time.Hour {
		return 0, nil
	}
	return 1 << 30, nil
}

func (d *reckonedDisk) list(context.Context) (bool, time.Duration) {
	n := min(d.listPages, max(1, int64(vacuumReadAhead/d.read)))
	d.listPages -= n
	took := time.Duration(n) * d.read
	d.clock += took
	return d.listPages == 0, took
}

func (d *reckonedDisk) step(_ context.Context, pages int64) (vacuumTurn, error) {
	d.begun = append(d.begun, d.clock)
	read := min(pages, max(vacuumLookPages, int64(vacuumReadAhead/d.read)))
	turn := vacuumTurn{pages: min(read, max(vacuumLookPages, int64(vacuumHold/d.write)))}
	d.clock += time.Duration(read) * d.read
	if d.tries++; d.refuses > 0 && d.tries%int64(d.refuses) == 0 {
		return vacuumTurn{}, fmt.Errorf("incremental vacuum: %w", errWriteGateTimeout)
	}
	turn.held = time.Duration(turn.pages) * d.write
	turn.all = time.Duration(read)*d.read + turn.held
	d.clock += turn.held
	d.longest = max(d.longest, turn.held)
	d.given += turn.pages * 4096
	return turn, nil
}

func (d *reckonedDisk) people() bool { return d.there }

func (d *reckonedDisk) rest(_ context.Context, pause time.Duration) error {
	d.clock += pause
	d.longestRest = max(d.longestRest, pause)
	return nil
}

// The disk decides how much space goes back: the steps grow until one holds the writer
// for its time, and take a tenth of the time while people are there. Neither a long
// list of free pages nor a busy writer brings it to a standstill.
func TestVacuumPaceFollowsTheDisk(t *testing.T) {
	const mb = 1 << 20
	quick := reckonedDisk{read: 50 * time.Microsecond, write: 20 * time.Microsecond, listPages: 3500}
	slow := reckonedDisk{read: 7 * time.Millisecond, write: 200 * time.Microsecond, listPages: 3500}
	for name, tc := range map[string]struct {
		disk    reckonedDisk
		there   bool
		refuses int
		least   int64
	}{
		"quick, people there": {quick, true, 0, 10 << 10 * mb},
		"quick, nobody":       {quick, false, 0, 50 << 10 * mb},
		"slow, people there":  {slow, true, 0, 150 * mb},
		"slow, nobody":        {slow, false, 0, 800 * mb},
		"slow, people there, every second refused": {slow, true, 2, 75 * mb},
		"slow, people there, every third refused":  {slow, true, 3, 75 * mb},
	} {
		t.Run(name, func(t *testing.T) {
			d := tc.disk
			d.there, d.refuses = tc.there, tc.refuses
			released, err := releasePages(t.Context(), &d)
			if err != nil || released*4096 != d.given {
				t.Fatalf("released %d pages of %d bytes: %v", released, d.given, err)
			}
			if d.given < tc.least {
				t.Errorf("%d MB in an hour, want %d", d.given/mb, tc.least/mb)
			}
			if d.longest > vacuumHoldMost || d.longestRest > 10*time.Second {
				t.Errorf("a step held the writer for %s, a pause was %s", d.longest, d.longestRest)
			}
			if first, second := d.begun[0], d.begun[1]; first > 2*time.Minute || second-first > time.Minute {
				t.Errorf("the first step after %s, the second %s later", first, second-first)
			}
			t.Logf("%d MB, first step after %s", d.given/mb, d.begun[0].Round(time.Second))
		})
	}
	broken := errors.New("the disk is gone")
	if _, err := releasePages(t.Context(), brokenDisk{broken}); !errors.Is(err, broken) {
		t.Errorf("goes on after a real error: %v", err)
	}

	grown := func() *vacuumPace {
		p := &vacuumPace{}
		for range 20 {
			p.took(vacuumTurn{pages: p.next(), held: time.Millisecond, all: time.Millisecond}, false)
		}
		if p.next() != vacuumStepMost {
			t.Fatalf("a quick disk ends at steps of %d pages", p.next())
		}
		return p
	}
	if p := grown(); p.took(vacuumTurn{1000, 10 * time.Millisecond, 10 * time.Millisecond, true}, true) != 90*time.Millisecond || p.next() != vacuumStepLeast {
		t.Errorf("after a step that somebody waited for comes one of %d pages", p.next())
	}
	if p := grown(); p.took(vacuumTurn{1000, vacuumHoldMost + 1, vacuumHoldMost + 1, false}, false) >= vacuumRest || p.next() != vacuumStepLeast {
		t.Errorf("after a long step comes one of %d pages", p.next())
	}
	if p := grown(); p.took(vacuumTurn{1000, vacuumSlow + 1, vacuumSlow + 1, false}, false) != vacuumRest {
		t.Error("no rest after a very long step")
	}
}

type brokenDisk struct{ err error }

func (d brokenDisk) free(context.Context) (int64, error)             { return 1000, nil }
func (d brokenDisk) list(context.Context) (bool, time.Duration)      { return true, 0 }
func (d brokenDisk) step(context.Context, int64) (vacuumTurn, error) { return vacuumTurn{}, d.err }
func (d brokenDisk) people() bool                                    { return false }
func (d brokenDisk) rest(context.Context, time.Duration) error       { return nil }

func TestReleaseFreePagesStandsStillWhileHeld(t *testing.T) {
	ctx := t.Context()
	db, err := OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE space_test_t(v BLOB);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<3000) INSERT INTO space_test_t SELECT randomblob(3000) FROM n;
		DELETE FROM space_test_t;`); err != nil {
		t.Fatal(err)
	}
	free := func() (n int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := free()
	if before <= vacuumSlackPages {
		t.Fatalf("%d pages are free, nothing to return", before)
	}
	// It asks before its first step. The check goes on until the test has looked.
	asked, looked := make(chan struct{}), make(chan struct{})
	held := func() bool {
		select {
		case <-looked:
			return false
		default:
		}
		select {
		case asked <- struct{}{}:
		case <-looked:
		}
		return true
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReleaseFreePages(HoldFreePages(ctx, held), db)
		done <- err
	}()
	for range 2 {
		select {
		case <-asked:
		case err := <-done:
			t.Fatalf("the pages went back during the check, %v", err)
		}
	}
	if now := free(); now != before {
		t.Errorf("%d pages went back during the check", before-now)
	}
	close(looked)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if now := free(); now > vacuumSlackPages {
		t.Errorf("%d pages are still free afterwards", now)
	}
}
