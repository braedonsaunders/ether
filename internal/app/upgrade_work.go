package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Give serving upgrade work its own cancellation so it can yield before
// the rest of shutdown waits for HTTP, clients or component joins.
func (a *App) startUpgradeWorkers(ctx context.Context, background *backgroundGroup) context.CancelFunc {
	ctx, stop := context.WithCancel(ctx)
	a.watchStop.mu.Lock()
	if a.watchStop.stopping {
		stop()
	} else {
		a.watchStop.stopUpgrade = stop
	}
	a.watchStop.mu.Unlock()
	background.run(ctx, "upgrade work", a.runUpgradeWork)
	background.run(ctx, "online work", a.serveOnlineWork)
	return stop
}

// runUpgradeWork is owned by the server's shutdown group. A separate
// sampler keeps session enumeration out of the SQLite page-cache callback.
//
// It finishes what an upgrade left for after listening: the copy of the
// database from before the upgrade (backfills wait for it), then it hands the
// client sort indexes to the online work queue once the catalogue can take
// them, reports the end of the online upgrade, rebuilds the indexes the
// database lacks once nothing of the upgrade is left (on every start), and
// runs the integrity check once the server is quiet. Every backfill and index build is online work
// (serveOnlineWork): none of it waits for a quiet server, and no client
// interrupts it.
func (a *App) runUpgradeWork(ctx context.Context) {
	if a.db == nil || store.DialectOf(a.db) != store.SQLite {
		return
	}
	path := filepath.Join(a.opts.DataDir, "ether.db")
	if store.UpgradeSnapshotPending(ctx, a.db) {
		// Reading the file competes with nothing a client waits for, and
		// the rest of the upgrade cannot start before it is done.
		// A copy that cannot be written is given up and logged, and the
		// upgrade goes on without it: so does the rest of this work, the
		// start's missing-index pass included. Only a server that is
		// stopping leaves it for the next start.
		if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil && ctx.Err() != nil {
			return
		}
	}
	upgrading := store.OnlineUpgrade(ctx, a.db).Pending()
	if !upgrading && a.availability != nil {
		a.availability.WakeSeasonRevisits()
	}
	scan := store.MigrationScanPending(path)
	sortQueued, repaired := false, false
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	idle := 0
	problem := ""
	lastProgress := time.Now()
	var lastSpaceError string
	for {
		if upgrading {
			status := store.OnlineUpgrade(ctx, a.db)
			problem = a.reportUpgradeProblem(problem, upgradeProblem(status, store.OnlineTableSwaps(ctx, a.db)))
			if status.Pending() && time.Since(lastProgress) >= 30*time.Second {
				lastProgress = time.Now()
				a.publishDashboard()
			}
		}
		if upgrading && !store.OnlineUpgrade(ctx, a.db).Pending() {
			upgrading = false
			problem = a.reportUpgradeProblem(problem, "")
			a.log.Info("database: the upgrade finished in the background", "steps", store.OnlineUpgrade(ctx, a.db).Steps)
			// The console drops its progress line now rather than at its next poll.
			a.publishDashboard()
			// New tables and indexes are planned with real statistics from
			// the next maintenance pass rather than from defaults.
			a.catalog.WakePlannerStats()
			if a.availability != nil {
				a.availability.WakeSeasonRevisits()
			}
		}
		sortPending := a.catalog.ClientSortPending()
		if sortPending && !sortQueued && a.catalog.TierMigrationDone(ctx) {
			a.catalog.QueueClientSortIndexes()
			sortQueued = true
		}
		if !repaired && !upgrading && !sortPending && !a.upgradeSpacePending.Load() {
			// The schema is the one this release describes: the indexes
			// the database should have and lacks are rebuilt, on every
			// start, as on PostgreSQL (runDeferredPostgresIndexes).
			repaired = true
			a.repairMissingIndexes()
		}
		if !upgrading && !sortPending && !scan && !a.upgradeSpacePending.Load() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if store.OnlineUpgrade(ctx, a.db).Pending() || a.catalog.ClientSortPending() {
			idle = 0
			continue
		}
		if a.upgradeSpacePending.Load() {
			idle = 0
			if err := a.releaseUpgradeSpace(ctx, path); err != nil && ctx.Err() == nil {
				if detail := err.Error(); detail != lastSpaceError {
					a.log.Warn("database: will retry returning space after the upgrade", "err", err)
					lastSpaceError = detail
				}
			} else {
				lastSpaceError = ""
			}
			continue
		}
		if !scan {
			continue
		}
		// Once the upgrade is complete, wait for thirty quiet seconds before
		// opening a full-file read snapshot.
		if a.sqliteReadGate.ClientBusy() || a.activeSessionCount() > 0 {
			idle = 0
			continue
		}
		if idle++; idle < 30 || !a.integrityChecking.CompareAndSwap(false, true) {
			continue
		}
		result, err := a.checkUpgrade(ctx, path)
		a.integrityChecking.Store(false)
		idle = 0
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.log.Warn("database: will retry post-upgrade integrity check", "err", err)
			continue
		}
		a.recordIntegrity(result)
		scan = store.MigrationScanPending(path)
		if !result.OK {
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
			a.recordOnlineIndexMismatch(err)
			// A step of an upgrade that fails shows in the console now.
			a.publishDashboard()
		}
	})
}

// A quick check may have missed the index mismatch that stopped online work.
func (a *App) recordOnlineIndexMismatch(err error) {
	if !store.IsSQLiteIndexCorrupt(err) {
		return
	}
	finding := "SQLite reported an index mismatch during the database upgrade: " + err.Error()
	last := a.integrity.Load()
	if last == nil || last.OK || !slices.Contains(last.Findings, finding) {
		a.recordIntegrity(store.Integrity{Findings: []string{finding}, Checked: time.Now().UTC()})
	}
}

func (a *App) checkUpgrade(ctx context.Context, path string) (store.Integrity, error) {
	if a.databaseIntegrityDeferred(ctx) {
		return store.Integrity{}, errIntegrityDeferred
	}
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

// upgradeProblem says why the online upgrade is not getting anywhere, "" when
// it is: no turn of its work has succeeded for a long time (store's
// upgradeStallAfter), or a table's rebuild keeps starting over because
// something changes the table under it.
func upgradeProblem(status store.OnlineUpgradeStatus, swaps []store.TableSwapStats) string {
	if status.Stalled > 0 {
		return fmt.Sprintf("the database upgrade has made no progress for %s (%d of %d steps done)", status.Stalled.Round(time.Minute), status.Done, status.Steps)
	}
	for _, swap := range swaps {
		if swap.Restarts >= store.SwapRestartsProblem {
			return fmt.Sprintf("the database upgrade's rebuild of %s has started over %d times", swap.Table, swap.Restarts)
		}
	}
	return ""
}

// reportUpgradeProblem logs and raises a problem when it begins or changes,
// clears it when it ends, and returns the problem now reported.
func (a *App) reportUpgradeProblem(reported, problem string) string {
	if problem == reported {
		return reported
	}
	if problem != "" {
		a.log.Warn("database: "+problem, "component", "database_upgrade")
		a.observeSystemHealth("database_upgrade", "degraded", problem)
	} else {
		a.observeSystemHealth("database_upgrade", "ok", "the database upgrade is making progress")
	}
	return problem
}
