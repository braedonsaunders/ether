package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "episode_order_policy_backfill"
	store.RegisterAfter(component, "catalog", "libraries", "collections")
	// The step is the function below; a step with one runs no SQL of its own.
	store.Register(component, 1, "SELECT 1;")
	store.RegisterApply(component, 1, seedLegacyLibraryOrders)
}

func seedLegacyLibraryOrders(ctx context.Context, tx *sql.Tx) error {
	libs, err := libraries.LegacyEpisodeOrderLibraries(ctx, tx)
	if err != nil {
		return err
	}
	for _, lib := range libs {
		f := libraryScopeFilter(lib, core.Filter{})
		var where []string
		var args []any
		if f.CollectionMembers != 0 {
			where = append(where, `EXISTS (SELECT 1 FROM collections_members cm WHERE cm.spec_id=? AND cm.key=t.key AND cm.shared=1)`)
			args = append(args, f.CollectionMembers)
		} else {
			for _, source := range f.CatalogueSources {
				if source == "tmdb-tv" {
					where = append(where, `t.tmdb_id>0`)
					continue
				}
				if source == string(core.MetadataManual) && f.ManualLibraryID != 0 {
					source = core.ManualMembershipSource(f.ManualLibraryID)
				}
				where = append(where, `EXISTS (SELECT 1 FROM libraries_catalogue_members lm WHERE lm.source_id=? AND lm.key=t.key)`)
				args = append(args, core.CatalogueSourceStorageKey(source))
			}
		}
		if len(where) == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_order_publication_jobs(show_key)
 SELECT t.key FROM catalog_titles t WHERE t.type='show' AND t.manual_type<>'show' AND (`+strings.Join(where, " OR ")+`)
 ON CONFLICT(show_key) DO NOTHING`, args...); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE catalog_order_policy_upgrade`)
	return err
}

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
	// The plugin's own data changed, so its shows are read again.
	change := catalog.OrderProviderChange{Providers: []core.MetadataSourceID{provider}, Refresh: true}
	if slices.Contains(a.cfg.Read().Catalog.MetadataFallbacks, string(provider)) {
		change.Providers = nil
		a.logMediaScanError(ctx, a.catalog.QueueOrderProviderChanges(ctx, change))
		return
	}
	a.logMediaScanError(ctx, a.catalog.QueueOrderProviderChanges(ctx, change))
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
			tx, err := a.db.BeginTx(ctx, nil)
			if err == nil {
				err = a.catalog.RecordOrderPolicyChange(ctx, tx, libraryScopeFilter(lib, core.Filter{}))
				if err == nil {
					err = tx.Commit()
				}
				_ = tx.Rollback()
			}
			a.logMediaScanError(ctx, err)
		}
	}
	a.catalog.WakeOrderPublication()
}

func (a *App) wireLibraryEpisodeOrders(ctx context.Context, initial config.Config) error {
	if a.libraries == nil {
		return nil
	}
	a.libraries.SetOrderPolicyWriter(func(ctx context.Context, tx *sql.Tx, old, next core.Library) error {
		var filters []core.Filter
		for _, lib := range []core.Library{old, next} {
			if lib.ID != 0 && libraryHasEpisodeOrders(lib) {
				filters = append(filters, libraryScopeFilter(lib, core.Filter{}))
			}
		}
		return a.catalog.RecordOrderPolicyChange(ctx, tx, filters...)
	})
	a.libraries.SetOrderPolicyChangeHook(a.catalog.WakeOrderPublication)
	a.catalog.SetLibrariesChooseOrder(a.libraries.NamesMetadataSource)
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
		// Shows are read from a provider again when its data or account can
		// differ: another language, another key or Plex account, or a
		// provider switched back on. A new fallback order or a provider
		// switched off only re-selects, which reads a show whose selection
		// has to move and no other.
		refresh := old.Language != now.Language || old.TMDBKey != now.TMDBKey || old.TVDBKey != now.TVDBKey ||
			old.TMDBDisabled && !now.TMDBDisabled || old.TVDBDisabled && !now.TVDBDisabled ||
			prior.Plex.Claimed != next.Plex.Claimed || prior.Plex.OwnerPlexID != next.Plex.OwnerPlexID ||
			prior.Plex.ClaimGeneration != next.Plex.ClaimGeneration
		// Config subscribers run under the config write lease. The worker
		// acquires its read lease only when committing, after this returns.
		// Every node sees the same edit; the signature lets one of them queue it.
		a.logMediaScanError(a.catalogJobs, a.catalog.QueueOrderProviderChanges(a.catalogJobs, catalog.OrderProviderChange{
			Refresh: refresh, Signature: orderProviderSignature(next),
		}))
	})
	return nil
}

// orderProviderSignature names the settings that decide which order a show
// selects, without storing any of them.
func orderProviderSignature(cfg config.Config) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%q %t %q %t %q %q %t %v %v", cfg.Catalog.MetadataFallbacks,
		cfg.Catalog.TMDBDisabled, cfg.Catalog.TMDBKey, cfg.Catalog.TVDBDisabled, cfg.Catalog.TVDBKey, cfg.Catalog.Language,
		cfg.Plex.Claimed, cfg.Plex.OwnerPlexID, cfg.Plex.ClaimGeneration)
	return hex.EncodeToString(sum.Sum(nil))
}
