package app

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// runUpgradeWork is owned by the server's shutdown group. A separate
// sampler keeps session enumeration out of the SQLite page-cache callback.
func (a *App) runUpgradeWork(ctx context.Context) {
	if a.db == nil || store.DialectOf(a.db) != store.SQLite {
		return
	}
	path := filepath.Join(a.opts.DataDir, "ether.db")
	if !store.MigrationScanPending(path) && !a.catalog.ClientSortPending() {
		return
	}
	for ctx.Err() == nil {
		if !a.waitUpgradeIdle(ctx) {
			return
		}
		if a.catalog.ClientSortPending() && a.catalog.TierMigrationDone(ctx) {
			err := a.buildUpgradeIndexes(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, store.ErrWriteGateBusy) {
					a.log.Warn("database: will retry client sort indexes", "err", err)
				}
				continue
			}
		}
		if !store.MigrationScanPending(path) {
			if a.catalog.ClientSortPending() {
				continue
			}
			return
		}
		if !a.integrityChecking.CompareAndSwap(false, true) {
			continue
		}
		result, err := a.checkUpgrade(ctx, path)
		a.integrityChecking.Store(false)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.log.Warn("database: will retry post-upgrade integrity check", "err", err)
			continue
		}
		a.recordIntegrity(result)
		if !result.OK || !a.catalog.ClientSortPending() {
			return
		}
	}
}

func (a *App) waitUpgradeIdle(ctx context.Context) bool {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	idle := 0
	for idle < 30 {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if a.sqliteReadGate.ClientBusy() || a.activeSessionCount() > 0 {
				idle = 0
			} else {
				idle++
			}
		}
	}
	return true
}

func (a *App) checkUpgrade(ctx context.Context, path string) (store.Integrity, error) {
	scan, cancel := context.WithCancel(ctx)
	var playing atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-scan.Done():
				return
			case <-tick.C:
				playing.Store(a.activeSessionCount() > 0)
			}
		}
	}()
	defer func() { cancel(); <-done }()
	return store.CheckUpgrade(scan, a.db, path, func() bool { return playing.Load() || a.sqliteReadGate.ClientBusy() })
}

// Each analysed index commits independently. A client arriving during a
// build interrupts the current index without discarding completed ones.
func (a *App) buildUpgradeIndexes(ctx context.Context) error {
	build, cancel := context.WithCancel(ctx)
	defer cancel()
	defer a.sqliteReadGate.WatchIndexBuild(cancel)()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-build.Done():
				return
			case <-ticker.C:
				if a.activeSessionCount() > 0 {
					cancel()
					return
				}
			}
		}
	}()
	var err error
	store.RunUpgradeIO(func() { err = a.catalog.BuildClientSortIndexes(build) })
	stopped := build.Err()
	cancel()
	<-done
	if stopped != nil {
		return stopped
	}
	return err
}
