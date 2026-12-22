package app

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
)

type updateSpaceResponse struct {
	Version string `json:"version"`
	store.UpdateSpaceEstimate
}

type updateSpaceCache struct {
	mu      sync.Mutex
	plan    *updater.SQLiteUpgradePlan
	space   *updateSpaceResponse
	expires time.Time
}

func (a *App) estimateUpdateSpace(ctx context.Context, offer *updater.AvailableUpdate) *updateSpaceResponse {
	if offer == nil || a.updates == nil || a.db == nil || store.DialectOf(a.db) != store.SQLite {
		return nil
	}
	unknown := &updateSpaceResponse{Version: offer.Version, UpdateSpaceEstimate: store.UnknownUpdateSpace()}
	plan := offer.SQLiteUpgrade
	if plan == nil || plan.Model != store.SQLiteUpgradeSpaceModel ||
		updater.ReleaseVersionKey(plan.Version) != updater.ReleaseVersionKey(offer.Version) || a.upgradeSpacePending.Load() {
		return unknown
	}
	c := &a.updates.space
	if !c.mu.TryLock() {
		return unknown
	}
	defer c.mu.Unlock()
	if c.plan == plan && c.space != nil && time.Now().Before(c.expires) {
		return c.space
	}
	// The status page polls. Recount the library at most once a minute for
	// a given offer, and cap the read when a cold volume is busy.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	space := store.EstimateSQLiteUpdateSpace(ctx, a.db, filepath.Join(a.opts.DataDir, "ether.db"), plan.Receipts)
	c.plan = plan
	c.space = &updateSpaceResponse{Version: offer.Version, UpdateSpaceEstimate: space}
	c.expires = time.Now().Add(time.Minute)
	return c.space
}
