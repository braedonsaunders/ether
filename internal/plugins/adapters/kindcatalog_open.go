package adapters

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
)

const kindOpenJobCooldown = time.Minute

// QueueLibraryOpen is called with an owner-authorized library. It admits one
// background refresh per plugin job, shared by kinds declaring the same job.
func (c *KindCatalog) QueueLibraryOpen(ctx context.Context, lib core.Library) {
	if c == nil || c.mgr == nil || c.items == nil || lib.Source != core.LibraryPlugin {
		return
	}
	kind, err := c.kindForLibrary(ctx, lib)
	if err != nil || kind.Decl.Sync.OpenJob == "" {
		return
	}
	name := kind.Decl.Sync.OpenJob
	key := [2]string{kind.PluginID, name}
	if !c.admitKindOpenJob(key) {
		return
	}
	if !c.background.Start(func(ctx context.Context) {
		defer c.finishKindOpenJob(key)
		if !c.IsPluginLibraryActive(ctx, lib) || !c.mgr.PrepareOpenedKind(ctx, kind.PluginID, name) {
			return
		}
		kinds, err := c.items.ListKinds(ctx, kind.PluginID)
		if err != nil {
			return
		}
		for _, candidate := range kinds {
			if candidate.Decl.Sync.OpenJob == name {
				c.items.StartManualSync(candidate.PluginID, candidate.KindKey, pluginitems.SyncOptions{})
			}
		}
	}) {
		c.finishKindOpenJob(key)
	}
}

func (c *KindCatalog) admitKindOpenJob(key [2]string) bool {
	c.openJobsMu.Lock()
	defer c.openJobsMu.Unlock()
	if c.openJobs == nil {
		c.openJobs = make(map[[2]string]time.Time)
	}
	now := time.Now()
	for entry, finished := range c.openJobs {
		if !finished.IsZero() && now.Sub(finished) >= kindOpenJobCooldown {
			delete(c.openJobs, entry)
		}
	}
	if _, exists := c.openJobs[key]; exists {
		return false
	}
	c.openJobs[key] = time.Time{}
	return true
}

func (c *KindCatalog) finishKindOpenJob(key [2]string) {
	c.openJobsMu.Lock()
	defer c.openJobsMu.Unlock()
	c.openJobs[key] = time.Now()
}
