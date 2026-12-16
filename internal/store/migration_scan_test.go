package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDeferredMigrationScanProtectsRollbackUntilMaintenance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	finishMigrationScan(path)
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("lost unfinished migration marker", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := deferMigrationScan(cancelled, db, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ledger check: %v", err)
	}
	if err := deferMigrationScan(t.Context(), db, path); err != nil {
		t.Fatal(err)
	}
	if err := Maintain(cancelled, db); err == nil {
		t.Fatal("cancelled maintenance succeeded")
	}
	if state, err := os.ReadFile(marker); err != nil || string(state) != migrationScanPending {
		t.Fatalf("pending marker %q: %v", state, err)
	}
	if err := Maintain(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verified marker: %v", err)
	}
}
