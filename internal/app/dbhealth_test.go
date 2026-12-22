package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOnlineIndexMismatchReplacesCleanDatabaseStatus(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE test_titles(id INTEGER PRIMARY KEY, title TEXT NOT NULL);
		INSERT INTO test_titles VALUES(1,'a'),(2,'b'),(3,'c');
		CREATE INDEX test_titles_index ON test_titles(CASE WHEN id=2 THEN 'x' ELSE title END);
		PRAGMA writable_schema=ON;
		UPDATE sqlite_schema SET sql='CREATE INDEX test_titles_index ON test_titles(title)'
			WHERE name='test_titles_index';
		PRAGMA schema_version=99;
		PRAGMA writable_schema=OFF;`); err != nil {
		t.Fatal(err)
	}
	previous, err := store.QuickCheck(ctx, db)
	if err != nil || !previous.OK {
		t.Fatalf("quick check should miss the mismatched entry: %+v, %v", previous, err)
	}
	a := &App{db: db, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	a.recordIntegrity(previous)
	_, err = db.ExecContext(ctx, `DELETE FROM test_titles WHERE id=2`)
	if !store.IsSQLiteIndexCorrupt(err) {
		t.Fatalf("fixture should report SQLite index corruption: %v", err)
	}
	a.recordOnlineIndexMismatch(err)
	got := a.databaseHealth().Integrity
	if got == nil || got.OK || !strings.Contains(strings.Join(got.Findings, " "), "index mismatch") ||
		!strings.Contains(strings.Join(got.Findings, " "), "(779)") {
		t.Fatalf("database health did not report the index mismatch: %+v", got)
	}
	a.recordOnlineIndexMismatch(err)
	if a.integrity.Load() != got {
		t.Fatal("retrying the same failed work recorded it as a new finding")
	}
}

func TestSQLiteIntegrityChecksDeferWhileUpgradeIsPending(t *testing.T) {
	ctx := t.Context()
	opts := serverStoreOptions(false)
	opts.DataDir, opts.Logger = t.TempDir(), quietLog()
	legacy := store.WithMigrationCeiling(ctx, map[string]int{"availability_console_reads": 0, "availability_title_checks_retired": 0})
	db, _, err := store.OpenWith(legacy, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	opts.OnlineUpgrade, opts.DeferMigrationScan = true, true
	db, _, err = store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := &App{db: db, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	defer a.background.Close()
	last := store.Integrity{OK: true, Checked: time.Now()}
	a.recordIntegrity(last)
	if !store.OnlineUpgrade(ctx, db).Pending() {
		t.Fatal("fixture has no pending online migration")
	}
	status, err := a.checkDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	health := status.(databaseHealth)
	check, err := json.Marshal(health.Check)
	if err != nil || string(check) != `{"deferred":true}` {
		t.Fatalf("manual check returned %s, err %v", check, err)
	}
	if err := a.maintainDatabase(ctx); !errors.Is(err, errIntegrityDeferred) {
		t.Fatalf("maintenance check during upgrade: %v", err)
	}
	if _, err := a.checkUpgrade(ctx, filepath.Join(opts.DataDir, "ether.db")); !errors.Is(err, errIntegrityDeferred) {
		t.Fatalf("automatic check during upgrade: %v", err)
	}
	if a.integrityChecking.Load() || a.background.Idle() != nil || health.Integrity == nil || !health.Integrity.Checked.Equal(last.Checked) {
		t.Fatalf("deferral started a reader or replaced the last integrity result: %+v", health)
	}
	t.Run("maintenance queue remains available", func(t *testing.T) {
		cfg, err := config.Open(opts.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		if err := cfg.Update(func(c *config.Config) error {
			c.Updates.MaintenanceStart, c.Updates.MaintenanceEnd = "00:00", "00:00"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		a.cfg = cfg
		a.maintenance.wake = make(chan struct{}, 1)
		var vaultRuns int
		a.vaultCompact = func(context.Context) error { vaultRuns++; return nil }
		now := time.Now().Truncate(time.Second)
		due, lastRun := now.Add(-time.Minute), now.Add(-24*time.Hour)
		for id, next := range map[string]time.Time{"retention": now.Add(time.Hour), "database": due, "vault": due} {
			if err := a.saveMaintenance(ctx, id, lastRun, next, "", nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.requestMaintenance(ctx, "database", true); !errors.Is(err, errIntegrityDeferred) || a.maintenance.request != nil {
			t.Fatalf("deferred database request claimed the queue: request=%+v, err=%v", a.maintenance.request, err)
		}
		// The upgrade may appear after a manual request has been queued.
		a.maintenance.request = &maintenanceRequest{id: "database", confirmed: true}
		quietest := 0
		if err := a.maintenancePass(ctx, &quietest); err != nil || vaultRuns != 1 || a.maintenance.request != nil {
			t.Fatalf("scheduled vault task blocked by deferred database maintenance: runs=%d, request=%+v, err=%v", vaultRuns, a.maintenance.request, err)
		}
		if _, err := a.requestMaintenance(ctx, "vault", true); err != nil {
			t.Fatalf("manual vault task blocked: %v", err)
		}
		if err := a.maintenancePass(ctx, &quietest); err != nil || vaultRuns != 2 {
			t.Fatalf("manual vault task did not run: runs=%d, err=%v", vaultRuns, err)
		}
		var gotLast, gotNext int64
		var failure string
		if err := db.QueryRowContext(ctx, `SELECT last_run,next_due,failure FROM maintenance_task WHERE id='database'`).Scan(&gotLast, &gotNext, &failure); err != nil {
			t.Fatal(err)
		}
		if gotLast != lastRun.Unix() || gotNext != due.Unix() || failure != "" {
			t.Fatalf("deferred database task changed its schedule: last=%d next=%d failure=%q", gotLast, gotNext, failure)
		}
	})

	if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatal(err)
	}
	if a.databaseIntegrityDeferred(ctx) {
		t.Fatal("check is still deferred after the upgrade")
	}
	res, err := a.checkUpgrade(ctx, filepath.Join(opts.DataDir, "ether.db"))
	if err != nil || !res.OK || res.Skipped {
		t.Fatalf("post-upgrade integrity check: %+v, %v", res, err)
	}
}

func TestDatabaseHealthReportsHeldProgress(t *testing.T) {
	if h := (&App{cluster: cluster.NewSolo(cluster.Local{}, nil)}).databaseHealth(); h.Clustered || h.State != "ok" || !h.Reachable {
		t.Fatalf("standalone %+v", h)
	}
	db := store.OpenTest(t)
	avail := store.NewAvailability(nil)
	fm := &fakeMembers{Solo: cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "self"}}, nil)}
	a := &App{cluster: fm, dbAvail: avail, state: state.New(db, state.Options{Availability: avail})}
	defer a.state.Close(context.Background())
	if h := a.databaseHealth(); !h.Clustered || h.State != "ok" || h.Held != 0 {
		t.Fatalf("healthy %+v", h)
	}
	avail.Fail(syscall.ECONNREFUSED)
	if err := a.state.Progress(context.Background(), 1, core.MovieKey(1), 10*time.Minute, time.Hour, "playing"); err != nil {
		t.Fatal(err)
	}
	h := a.databaseHealth()
	if h.State != "degraded" || h.Reachable || h.DownSince == nil || h.Held != 1 || len(h.Outboxes) != 1 ||
		!strings.Contains(h.Message, "progress is being held") {
		t.Fatalf("degraded %+v", h)
	}
	avail.OK()
	deadline := time.Now().Add(5 * time.Second)
	for a.databaseHealth().State != "ok" {
		if time.Now().After(deadline) {
			t.Fatalf("never recovered: %+v", a.databaseHealth())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDatabaseRecheckPreservesFindingsOnFailure(t *testing.T) {
	db := store.OpenTest(t)
	a := &App{db: db, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	prior := store.Integrity{Findings: []string{"preserved evidence"}, Checked: time.Now()}
	a.recordIntegrity(prior)
	finished := func() {
		t.Helper()
		if idle := a.background.Idle(); idle != nil {
			<-idle
		}
	}
	check := func() databaseHealth {
		t.Helper()
		v, err := a.checkDatabase(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return v.(databaseHealth)
	}

	// A check that runs (the maintenance task's) is joined, not started again.
	a.integrityChecking.Store(true)
	if h := check(); h.Check == nil || h.Check.State != "running" {
		t.Fatalf("a click during a running check reported %+v", h.Check)
	}
	finished()
	if a.integrity.Load().OK || !a.integrityChecking.Load() {
		t.Fatal("a click during a running check started a second one")
	}
	a.integrityChecking.Store(false)

	// The click answers with the check running, and its result follows.
	if h := check(); h.Check == nil || h.Check.State != "running" {
		t.Fatalf("the started check reported %+v", h.Check)
	}
	finished()
	if h := a.databaseHealth(); h.Check != nil || h.Integrity == nil || !h.Integrity.OK {
		t.Fatalf("after the check the status is check=%+v integrity=%+v", h.Check, h.Integrity)
	}

	// A check that cannot run keeps the last result and says why.
	a.recordIntegrity(prior)
	db.Close()
	check()
	finished()
	h := a.databaseHealth()
	if h.Integrity == nil || h.Integrity.OK || h.Integrity.Findings[0] != "preserved evidence" {
		t.Fatalf("a check that could not run changed the result to %+v", h.Integrity)
	}
	if h.Check == nil || h.Check.State != "failed" || h.Check.Error == "" {
		t.Fatalf("a check that could not run reported %+v", h.Check)
	}

	// A stopping server starts no check.
	a.background.Close()
	if _, err := a.checkDatabase(context.Background()); err == nil {
		t.Fatal("a check started while the server stops")
	}
	if a.integrityChecking.Load() {
		t.Fatal("a check that never started is still marked running")
	}
}
