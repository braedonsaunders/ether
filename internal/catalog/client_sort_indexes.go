package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const ClientSortMigration = "catalog_client_sort"

func init() {
	var ddl strings.Builder
	var online []store.SQLiteIndex
	for _, sort := range []core.SortOrder{core.SortYear, core.SortRating, core.SortDuration, core.SortUpdated} {
		for _, desc := range []bool{false, true} {
			dir, suffix := " ASC", "_asc"
			if desc {
				dir, suffix = " DESC", "_desc"
			}
			name := "catalog_client_sort_" + clientSortColumn(sort) + suffix
			on := " ON catalog_titles(type,adult," + clientSortColumn(sort) + dir + ",key ASC)"
			ddl.WriteString("CREATE INDEX " + name + on + ";\n")
			name = onlineClientSortIndex(name)
			online = append(online, store.SQLiteIndex{Name: name, DDL: "CREATE INDEX IF NOT EXISTS " + name + on})
		}
	}
	store.RegisterAfter(ClientSortMigration, "catalog")
	store.Register(ClientSortMigration, 1, ddl.String())
	store.RegisterSQLiteDeferredIndexes(ClientSortMigration, online)
}

func onlineClientSortIndex(name string) string { return name + "_online" }

// clientSortColumn is the stored column an index of this migration orders by.
func clientSortColumn(sort core.SortOrder) string {
	switch sort {
	case core.SortYear:
		return "year"
	case core.SortRating:
		return "rating"
	case core.SortDuration:
		return "runtime_sec"
	default:
		return "fetched_at"
	}
}

func clientSortIndex(q core.BrowseQuery) string {
	if (q.Filter.Type != core.TypeMovie && q.Filter.Type != core.TypeShow) || len(q.SecondarySorts) != 0 || len(q.SortTerms) != 0 {
		return ""
	}
	// A rating page orders by the weighted rating; the planner finds its
	// catalog_titles_rating_weighted_* indexes itself.
	switch q.Sort {
	case core.SortYear, core.SortDuration, core.SortUpdated:
		dir := "_asc"
		if q.Desc {
			dir = "_desc"
		}
		return "catalog_client_sort_" + clientSortColumn(q.Sort) + dir
	default:
		return ""
	}
}

// ClientSortPending keeps queries on the unpinned plan until all eight
// indexes have committed with their statistics.
func (c *Catalog) ClientSortPending() bool {
	return c != nil && c.clientSortPending.Load()
}

// BuildClientSortIndexes builds the client sort indexes in the caller, one
// writer turn each. Tests use it; a server queues the same turns as online
// work (QueueClientSortIndexes).
func (c *Catalog) BuildClientSortIndexes(ctx context.Context) error {
	if !c.clientSortBuildable(ctx) {
		return nil
	}
	if err := store.ApplyDeferredIndex(ctx, c.db, ClientSortMigration); err != nil {
		return err
	}
	return c.loadClientSortIndexes(ctx)
}

// QueueClientSortIndexes hands the client sort indexes to the online work
// queue: one index per background-writer turn, which a client neither waits
// a quiet period for nor interrupts. Queries switch to them once all eight
// have committed with their statistics.
func (c *Catalog) QueueClientSortIndexes() {
	store.SubmitDeferredIndexes(c.db, ClientSortMigration, c.clientSortBuildable, c.loadClientSortIndexes)
}

// clientSortBuildable reports whether the client sort indexes are wanted and
// can be built now: the catalogue has moved to its tiers, whose table they
// are built on.
func (c *Catalog) clientSortBuildable(ctx context.Context) bool {
	return c.ClientSortPending() && c.TierMigrationDone(ctx) && !c.tier.hintsOff.Load()
}

func (c *Catalog) loadClientSortIndexes(ctx context.Context) error {
	var legacy bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=1)`, ClientSortMigration).Scan(&legacy); err != nil {
		return err
	}
	var online bool
	if !legacy {
		var err error
		online, err = store.DeferredSQLiteIndexesReady(ctx, c.db, ClientSortMigration)
		if err != nil {
			return err
		}
	}
	c.clientSortOnline.Store(online)
	c.clientSortPending.Store(!legacy && !online)
	return nil
}
