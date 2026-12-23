package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

// RunUpgradeIO runs on a disposable thread. Returning without unlocking it
// keeps a worker's reduced scheduling priority out of the normal Go pool.
func RunUpgradeIO(work func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		lowerUpgradePriority()
		work()
	}()
	<-done
}

// Only attach the pause hook to the private, short-lived integrity reader.
// A worker owns its OS thread throughout the scan. Normal connections keep
// the original cache with no extra work on their page reads.
var scanThreads sync.Map

func upgradePageCacheWait(purgeable bool) func() {
	if purgeable {
		if wait, ok := scanThreads.Load(upgradeThreadID()); ok {
			return wait.(func())
		}
	}
	return nil
}

type scanWaitKey struct{}

// CheckUpgrade runs the same full check as maintenance. A transient pause
// keeps SQLite's cursor, including progress inside a large table. Shutdown
// retains the marker so the next server can retry on a fresh WAL snapshot.
func CheckUpgrade(ctx context.Context, db *sql.DB, path string, busy func() bool) (Integrity, error) {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return Integrity{}, err
	}
	// A rollback-journal reader cannot pause with a shared lock held.
	// Release it on demand and retry. Also release the snapshot when
	// the WAL holds upgrade chunks or grows too far from interactive writes.
	scan, cancel := context.WithCancel(ctx)
	defer cancel()
	gate := gateOfDB(ctx, db)
	// The WAL that SQLite writes. One that cannot be measured may be
	// growing without bound behind the scan's snapshot, so the scan gives
	// it up as it does for one that grows (measureWAL logs why).
	wal := ""
	if strings.EqualFold(mode, "wal") {
		var err error
		if wal, err = SQLiteWALFile(ctx, db); err != nil {
			return Integrity{}, err
		}
	}
	var startSize int64
	if wal != "" {
		var err error
		if startSize, err = measureWAL(wal); err != nil {
			return Integrity{}, err
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		canPause := wal != "" && upgradeThreadID() != 0
		for {
			select {
			case <-scan.Done():
				return
			case <-tick.C:
				if (gate != nil && gate.walHolding.Load()) || (!canPause && busy()) {
					cancel()
					return
				}
				if wal != "" {
					if size, err := measureWAL(wal); err != nil || size > startSize+activeWALLimit {
						cancel()
						return
					}
				}
			}
		}
	}()
	var result Integrity
	var err error
	RunUpgradeIO(func() {
		wait := func() {
			for busy() && scan.Err() == nil {
				select {
				case <-scan.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
		result, err = QuickCheck(context.WithValue(scan, scanWaitKey{}, wait), db)
	})
	stopped := scan.Err()
	cancel()
	<-done
	if stopped != nil {
		return result, fmt.Errorf("upgrade scan interrupted: %w", stopped)
	}
	if err == nil && result.OK && !result.Skipped && ctx.Err() == nil {
		finishMigrationScan(path)
	}
	return result, err
}

func MigrationScanPending(path string) bool {
	state, err := os.ReadFile(path + PreMigrateSuffix + preMigrateIncomplete)
	return err == nil && string(state) == migrationScanPending
}
