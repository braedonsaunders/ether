package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestNewerBackupSettlesAnOlderBackupFailure(t *testing.T) {
	ctx := t.Context()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := &App{db: db, cfg: cfg, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	defer a.background.Close()
	a.backups = backup.New(db, cfg.Path(), filepath.Join(t.TempDir(), "backups"), 7)

	now := time.Now().Truncate(time.Second)
	saved := func(at time.Time) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE backup_settings SET last_run=? WHERE id=1`, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	task := maintenanceTask{id: "backup", interval: 24 * time.Hour}
	row := func() maintenanceRow {
		t.Helper()
		rows, err := a.maintenanceRows(ctx, []maintenanceTask{task}, now)
		if err != nil {
			t.Fatal(err)
		}
		return rows[0]
	}

	// An automatic run fails, and the last good backup is older.
	saved(now.Add(-72 * time.Hour))
	failed := now.Add(-48 * time.Hour)
	if err := a.saveMaintenance(ctx, task.id, failed, failed.Add(time.Hour), "disk full", nil); err != nil {
		t.Fatal(err)
	}
	if got := row(); got.Failure != "disk full" || got.LastRun == nil || !got.LastRun.Equal(failed) {
		t.Fatalf("the failed run should still show: %+v", got)
	}

	// A snapshot made afterwards worked.
	snapshot := now.Add(-time.Hour)
	saved(snapshot)
	if got := row(); got.Failure != "" || got.LastRun == nil || !got.LastRun.Equal(snapshot) || !got.due.Equal(snapshot.Add(task.interval)) {
		t.Fatalf("a newer backup should settle the old failure: %+v", got)
	}

	// A run that saves its backup and then fails is still a failure.
	during := now.Add(time.Minute)
	task.run = func(context.Context) error {
		saved(during)
		return errors.New("could not record the backup")
	}
	req := &maintenanceRequest{id: task.id, confirmed: true}
	a.maintenance.request = req
	if err := a.performMaintenance(ctx, now, task, maintenanceRow{ID: task.id}, req, 0); err != nil {
		t.Fatal(err)
	}
	if got := row(); got.Failure != "could not record the backup" || got.LastRun == nil || !got.LastRun.Equal(during) {
		t.Fatalf("a failure after the backup was saved should show: %+v", got)
	}
	saved(during.Add(time.Minute))
	if got := row(); got.Failure != "" {
		t.Fatalf("the next good backup should settle it: %+v", got)
	}
}
