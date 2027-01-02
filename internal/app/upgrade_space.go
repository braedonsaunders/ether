package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	upgradeSpaceSuffix = ".upgrade-space-pending"
	// upgradeSpaceDelay is how long after a start the space an upgrade freed
	// stays in the file at least.
	upgradeSpaceDelay = 5 * time.Minute
)

func (a *App) upgradeSpaceDefersBackup(ctx context.Context, now time.Time) bool {
	if !a.upgradeSpacePending.Load() || store.OnlineUpgrade(ctx, a.db).Pending() {
		// The online upgrade already decides whether a stalled step can
		// take a backup. Space return happens after that work finishes.
		return false
	}
	marker, err := os.Stat(filepath.Join(a.opts.DataDir, "ether.db") + upgradeSpaceSuffix)
	// The marker survives restart. A blocked checkpoint must not keep
	// automatic backups off indefinitely.
	return err == nil && now.Before(marker.ModTime().Add(24*time.Hour))
}

func (a *App) prepareUpgradeSpace(ctx context.Context, path string) {
	marker := path + upgradeSpaceSuffix
	_, err := os.Stat(marker)
	if err != nil && !store.OnlineUpgrade(ctx, a.db).Pending() && !store.MigrationScanPending(path) {
		return
	}
	a.upgradeSpacePending.Store(true)
	// A small marker keeps reclamation due after a restart even when disk
	// pressure prevented a pre-upgrade backup from being written.
	if err != nil {
		if err := atomicfile.Write(marker, nil, 0o600); err != nil {
			a.log.Warn("database: could not remember post-upgrade space cleanup", "err", err)
		}
	}
}

func (a *App) releaseUpgradeSpace(ctx context.Context, path string) error {
	pending, err := store.UpgradeCopiesPending(ctx, a.db)
	if err != nil || pending {
		return err
	}
	mode, err := store.SQLiteAutoVacuum(ctx, a.db)
	if err != nil {
		return err
	}
	if mode == store.SQLiteAutoVacuumNone {
		// Keep the durable marker until conversion, but allow the delayed
		// integrity check and the owner's explicit compaction to proceed.
		a.upgradeSpacePending.Store(false)
		a.publishDashboard()
		return nil
	}
	before, beforeErr := livestat.Size(path)
	if _, err := store.ReleaseFreePages(store.HoldFreePages(store.MaintenanceWrite(ctx), a.databaseBeingChecked), a.db); err != nil {
		return err
	}
	// Windows does not shorten a file that is mapped into memory. Returning the pages can
	// take weeks, so the map goes only now that they are returned.
	store.SuspendSQLiteMmapForUpgrade(a.db, true)
	checkpointed, err := store.CheckpointUpgradeSpace(ctx, a.db, path)
	if err != nil || !checkpointed {
		return err
	}
	a.clearUpgradeSpaceMarker(path)
	a.upgradeSpacePending.Store(false)
	store.SuspendSQLiteMmapForUpgrade(a.db, false)
	if bytes, err := livestat.Size(path); err == nil && beforeErr == nil && bytes < before {
		a.log.Info("database: returned free space after the upgrade", "database_bytes", bytes, "freed_bytes", before-bytes)
	}
	a.publishDashboard()
	return nil
}

func (a *App) clearUpgradeSpaceMarker(path string) {
	if err := os.Remove(path + upgradeSpaceSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("database: could not clear post-upgrade space cleanup marker", "err", err)
	}
}

func (a *App) finishLegacyUpgradeSpace(ctx context.Context) {
	path := filepath.Join(a.opts.DataDir, "ether.db")
	if _, err := os.Stat(path + upgradeSpaceSuffix); err != nil {
		return
	}
	if checkpointed, err := store.CheckpointUpgradeSpace(ctx, a.db, path); err == nil && checkpointed {
		a.clearUpgradeSpaceMarker(path)
	}
}
