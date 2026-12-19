package app

import (
	"context"
	"reflect"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func libraryHasEpisodeOrders(lib core.Library) bool {
	return !lib.IsPluginBacked() && (lib.MediaType == core.TypeShow || lib.MediaType == "")
}

// Explicit refresh feeds the same worker as ingestion.
func (a *App) refreshLibraryEpisodeOrders(ctx context.Context, lib core.Library) error {
	if a.catalog == nil || !libraryHasEpisodeOrders(lib) {
		return nil
	}
	f := libraryAccessFilter(lib)
	f.Type = core.TypeShow
	q := core.BrowseQuery{Filter: f, Sort: core.SortKey, NoTotal: true, Limit: 200}
	for {
		page, err := a.catalog.Browse(catalog.WithPublishedMetadata(ctx), q)
		if err != nil {
			return err
		}
		if len(page.Items) == 0 {
			return nil
		}
		keys := make([]core.RatingKey, 0, len(page.Items))
		for _, show := range page.Items {
			keys = append(keys, show.Key)
		}
		if err := a.catalog.QueueOrderPublication(ctx, keys...); err != nil {
			return err
		}
		q.AfterKey = page.Items[len(page.Items)-1].Key
	}
}

func (a *App) queuePluginMetadataOrderChanges(ctx context.Context, provider core.MetadataSourceID) {
	if a.catalog == nil {
		return
	}
	if slices.Contains(a.cfg.Read().Catalog.MetadataFallbacks, string(provider)) {
		a.logMediaScanError(ctx, a.catalog.QueueOrderProviderChanges(ctx))
		return
	}
	a.logMediaScanError(ctx, a.catalog.QueueOrderProviderChanges(ctx, provider))
	if a.libraries == nil {
		return
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		a.logMediaScanError(ctx, err)
		return
	}
	for _, lib := range libs {
		if libraryHasEpisodeOrders(lib) && lib.MetadataSource == string(provider) {
			a.logMediaScanError(ctx, a.catalog.QueueOrderPolicyChanges(ctx, core.BrowseQuery{Filter: libraryScopeFilter(lib, core.Filter{})}))
		}
	}
}

func (a *App) wireLibraryEpisodeOrders(ctx context.Context, initial config.Config) error {
	if a.libraries == nil {
		return nil
	}
	read := func(ctx context.Context) (map[core.LibraryID]core.Library, error) {
		libs, err := a.libraries.List(ctx)
		out := make(map[core.LibraryID]core.Library, len(libs))
		for _, lib := range libs {
			if libraryHasEpisodeOrders(lib) {
				out[lib.ID] = lib
			}
		}
		return out, err
	}
	queue := func(ctx context.Context, lib core.Library) error {
		return a.catalog.QueueOrderPolicyChanges(ctx, core.BrowseQuery{Filter: libraryScopeFilter(lib, core.Filter{})})
	}
	previous, err := read(ctx)
	if err != nil {
		return err
	}
	// Legacy library defaults were not represented in resolved_order. Only
	// the migration can request this one-time reconciliation of those scopes.
	var upgrade bool
	if err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_order_policy_upgrade)`).Scan(&upgrade); err != nil {
		return err
	}
	if upgrade {
		for _, lib := range previous {
			if lib.MetadataSource == "" || lib.MetadataSource == string(core.MetadataTMDB) {
				continue
			}
			if err := queue(ctx, lib); err != nil {
				return err
			}
		}
		if _, err := a.db.ExecContext(ctx, `DELETE FROM catalog_order_policy_upgrade`); err != nil {
			return err
		}
	}
	var mu sync.Mutex
	a.libraries.SetOrderPolicyChangeHook(func() {
		mu.Lock()
		defer mu.Unlock()
		ctx := a.catalogJobs
		next, err := read(ctx)
		if err != nil {
			a.logMediaScanError(ctx, err)
			return
		}
		for id, old := range previous {
			current, kept := next[id]
			if !kept || !reflect.DeepEqual(libraryScopeFilter(old, core.Filter{}), libraryScopeFilter(current, core.Filter{})) {
				if err := queue(ctx, old); err != nil {
					a.logMediaScanError(ctx, err)
					return
				}
			}
		}
		for id, current := range next {
			old, existed := previous[id]
			if !existed || old.MetadataSource != current.MetadataSource || !reflect.DeepEqual(old, current) {
				if err := queue(ctx, current); err != nil {
					a.logMediaScanError(ctx, err)
					return
				}
			}
		}
		previous = next
	})
	last := initial
	a.cfg.Subscribe(func(next config.Config) {
		prior := last
		last = next
		old, now := prior.Catalog, next.Catalog
		if reflect.DeepEqual(old.MetadataFallbacks, now.MetadataFallbacks) &&
			old.TMDBDisabled == now.TMDBDisabled && old.TMDBKey == now.TMDBKey &&
			old.TVDBDisabled == now.TVDBDisabled && old.TVDBKey == now.TVDBKey && old.Language == now.Language &&
			prior.Plex.Claimed == next.Plex.Claimed && prior.Plex.OwnerPlexID == next.Plex.OwnerPlexID &&
			prior.Plex.ClaimGeneration == next.Plex.ClaimGeneration {
			return
		}
		// Config subscribers run under the config write lease. The worker
		// acquires its read lease only when committing, after this returns.
		a.logMediaScanError(a.catalogJobs, a.catalog.QueueOrderProviderChanges(a.catalogJobs))
	})
	return nil
}
