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
//
// It finishes what an upgrade left for after listening, in this order: the
// copy of the database from before the upgrade (backfills wait for it), the
// indexes the online upgrade and the client sort need, and the integrity
// check. Backfills themselves run in serveOnlineWork.
func (a *App) runUpgradeWork(ctx context.Context) {
	if a.db == nil || store.DialectOf(a.db) != store.SQLite {
		return
	}
	path := filepath.Join(a.opts.DataDir, "ether.db")
	if store.UpgradeSnapshotPending(ctx, a.db) {
		// Reading the file competes with nothing a client waits for, and
		// the rest of the upgrade cannot start before it is done.
		if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil {
			return
		}
	}
	online := store.OnlineUpgrade(ctx, a.db)
	if !store.MigrationScanPending(path) && !a.catalog.ClientSortPending() && !online.Pending() {
		return
	}
	upgrading := online.Pending()
	var starved time.Time
	for ctx.Err() == nil {
		quiet, ok := a.waitUpgradeIdle(ctx, &starved)
		if !ok {
			return
		}
		if store.OnlineIndexPending(ctx, a.db) {
			err := a.buildUpgradeIndexes(ctx, quiet, func(build context.Context) error {
				return store.BuildOnlineIndexes(build, a.db)
			})
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, store.ErrWriteGateBusy) {
					a.log.Warn("database: will retry upgrade indexes", "err", err)
				}
				continue
			}
			starved = time.Time{}
		}
		online = store.OnlineUpgrade(ctx, a.db)
		if upgrading && !online.Pending() {
			upgrading = false
			a.log.Info("database: the upgrade finished in the background", "steps", online.Steps)
			// The console drops its progress line now rather than at its next poll.
			a.publishDashboard()
			// New tables and indexes are planned with real statistics from
			// the next maintenance pass rather than from defaults.
			a.catalog.WakePlannerStats()
		}
		if !quiet {
			// Only the upgrade's own indexes are built while clients are
			// active; the optional work below waits for a quiet server.
			continue
		}
		if a.catalog.ClientSortPending() && a.catalog.TierMigrationDone(ctx) {
			err := a.buildUpgradeIndexes(ctx, true, a.catalog.BuildClientSortIndexes)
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
			if a.catalog.ClientSortPending() || online.Pending() {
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
		if !result.OK || (!a.catalog.ClientSortPending() && !online.Pending()) {
			return
		}
	}
}

// serveOnlineWork runs size-proportional writes (derived-table backfills,
// row upgrades) once the front door is open. Nothing submitted earlier ran.
func (a *App) serveOnlineWork(ctx context.Context) {
	if a.db == nil {
		return
	}
	store.ServeOnlineWork(ctx, a.db, func(work string, err error) {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, store.ErrWriteGateBusy) {
			a.log.Warn("database: will retry online work", "work", work, "err", err)
		}
	})
}

// An upgrade that needs an index to finish does not wait for a quiet server
// for ever. After this long it builds that index while clients are active;
// a foreground writer still interrupts the build.
const upgradeIndexPatience = 10 * time.Minute

// waitUpgradeIdle returns once the server has been quiet for thirty seconds
// (quiet), or once an index the online upgrade is ready for has waited
// upgradeIndexPatience since starved. ok is false when ctx ended.
func (a *App) waitUpgradeIdle(ctx context.Context, starved *time.Time) (quiet, ok bool) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	idle := 0
	for idle < 30 {
		select {
		case <-ctx.Done():
			return false, false
		case now := <-ticker.C:
			if a.sqliteReadGate.ClientBusy() || a.activeSessionCount() > 0 {
				idle = 0
			} else {
				idle++
			}
			switch {
			case !store.OnlineIndexPending(ctx, a.db):
				*starved = time.Time{}
			case starved.IsZero():
				*starved = now
			case now.Sub(*starved) >= upgradeIndexPatience:
				return false, true
			}
		}
	}
	return true, true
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

// Each analysed index commits independently. With yield, client reads and
// playback stop the pass; queued foreground writers always interrupt the
// current index.
func (a *App) buildUpgradeIndexes(ctx context.Context, yield bool, work func(context.Context) error) error {
	build, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	if yield {
		defer a.sqliteReadGate.WatchIndexBuild(cancel)()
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
	} else {
		close(done)
	}
	var err error
	store.RunUpgradeIO(func() { err = work(build) })
	stopped := build.Err()
	cancel()
	<-done
	if stopped != nil {
		return stopped
	}
	return err
}
