package catalog

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDeferredClientSortUpgrade(t *testing.T) {
	ctx := core.WithClientCatalogueCount(t.Context())
	opts := store.Options{DataDir: t.TempDir()}
	old, _, err := store.OpenWith(store.WithMigrationCeiling(ctx, map[string]int{ClientSortMigration: 0}), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	opts.DeferredSQLiteIndex = ClientSortMigration
	opts.DeferMigrationScan = true
	db, _, err := store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	check := func(want int) {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name GLOB 'catalog_client_sort_*'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != want || c.ClientSortPending() != (want == 0) {
			t.Fatalf("indexes %d, pending %v, want %d", count, c.ClientSortPending(), want)
		}
		for _, sort := range []core.SortOrder{core.SortYear, core.SortRating, core.SortDuration, core.SortUpdated} {
			if _, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: sort, Limit: 10}); err != nil {
				t.Fatalf("browse %s: %v", sort, err)
			}
		}
	}
	check(0)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_ = c.BuildClientSortIndexes(cancelled)
	check(0)
	if err := c.BuildClientSortIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	check(8)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatalf("migration ledger did not survive: %v", err)
	}
}
