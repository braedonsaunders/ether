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
			q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: sort, Desc: desc}
			dir := " ASC"
			if desc {
				dir = " DESC"
			}
			name := clientSortIndex(q)
			on := " ON catalog_titles(type,adult," + strings.TrimPrefix(sortColumn("t", sort), "t.") + dir + ",key ASC)"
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

// ClientSortPending keeps queries on the unpinned plan until all eight
// indexes have committed with their statistics.
func (c *Catalog) ClientSortPending() bool {
	return c != nil && c.clientSortPending.Load()
}

func (c *Catalog) BuildClientSortIndexes(ctx context.Context) error {
	if !c.ClientSortPending() || !c.TierMigrationDone(ctx) || c.tier.hintsOff.Load() {
		return nil
	}
	if err := store.ApplyDeferredIndex(ctx, c.db, ClientSortMigration); err != nil {
		return err
	}
	c.clientSortOnline.Store(true)
	c.clientSortPending.Store(false)
	return nil
}

func (c *Catalog) loadClientSortIndexes(ctx context.Context) error {
	var legacy bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=1)`, ClientSortMigration).Scan(&legacy); err != nil {
		return err
	}
	if legacy {
		return nil
	}
	online, err := store.DeferredSQLiteIndexesReady(ctx, c.db, ClientSortMigration)
	if err != nil {
		return err
	}
	c.clientSortOnline.Store(online)
	c.clientSortPending.Store(!online)
	return nil
}
