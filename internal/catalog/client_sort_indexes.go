package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const EpisodeShowSortMigration = "catalog_episode_show_sort"
const EpisodeSeekMigration = "catalog_episode_seek"
const ClientSortMigration = "catalog_client_sort"

func init() {
	var ddl strings.Builder
	for _, sort := range []core.SortOrder{core.SortYear, core.SortRating, core.SortDuration, core.SortUpdated} {
		for _, desc := range []bool{false, true} {
			q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: sort, Desc: desc}
			dir := " ASC"
			if desc {
				dir = " DESC"
			}
			ddl.WriteString("CREATE INDEX " + clientSortIndex(q) + " ON catalog_titles(type,adult," + strings.TrimPrefix(sortColumn("t", sort), "t.") + dir + ",key ASC);\n")
		}
	}
	store.RegisterAfter(ClientSortMigration, "catalog")
	store.Register(ClientSortMigration, 1, ddl.String())
}

func clientSortIndex(q core.BrowseQuery) string {
	if (q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow) || len(q.SecondarySorts) != 0 || len(q.SortTerms) != 0 {
		return ""
	}
	switch q.Sort {
	case core.SortYear, core.SortRating, core.SortDuration, core.SortUpdated:
		dir := "_asc"
		if q.Desc {
			dir = "_desc"
		}
		return "catalog_client_sort_" + strings.TrimPrefix(sortColumn("t", q.Sort), "t.") + dir
	default:
		return ""
	}
}

// ClientSortPending keeps both page and seek queries on the unpinned plan
// until all eight indexes and their planner statistics commit together.
func (c *Catalog) ClientSortPending() bool {
	return c != nil && c.clientSortPending.Load()
}

func (c *Catalog) SortIndexesPending() bool {
	return c != nil && (c.ClientSortPending() || c.episodeSortPending.Load() || c.episodeShowSortPending.Load())
}

func (c *Catalog) BuildClientSortIndexes(ctx context.Context) error {
	if !c.SortIndexesPending() || !c.TierMigrationDone(ctx) || c.tier.hintsOff.Load() {
		return nil
	}
	if c.episodeSortPending.Load() {
		if err := store.ApplyDeferredIndex(ctx, c.db, EpisodeSeekMigration, 3); err != nil {
			return err
		}
		c.episodeSortPending.Store(false)
	}
	if c.episodeShowSortPending.Load() {
		if err := store.ApplyDeferredIndex(ctx, c.db, EpisodeShowSortMigration, 3); err != nil {
			return err
		}
		c.episodeShowSortPending.Store(false)
	}
	if !c.ClientSortPending() {
		return nil
	}
	if err := store.ApplyDeferredIndex(ctx, c.db, ClientSortMigration, 1); err != nil {
		return err
	}
	c.clientSortPending.Store(false)
	return nil
}
