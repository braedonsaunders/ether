package catalog_test

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The titles of all collections are looked at after each start. Nearly always all of them
// belong to the library already, and then nothing is written: everybody who saves something
// would wait behind it while the disk is read.
func TestPromotingWritesOnlyWhatIsMissing(t *testing.T) {
	db, now := store.OpenTest(t), time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	var keys []core.RatingKey
	for id := int64(1); id <= 3; id++ {
		title := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film", Year: 2021, Released: now.AddDate(-5, 0, 0)}
		if err := cat.UpsertTitle(t.Context(), title, id < 3); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, title.Key)
	}
	for _, tc := range []struct {
		keys   []core.RatingKey
		writes bool
	}{{keys[:2], false}, {keys, true}, {keys, false}} {
		ctx, stats := store.WithQueryStats(t.Context())
		if err := cat.PromoteTitles(ctx, tc.keys); err != nil {
			t.Fatal(err)
		}
		if n := stats.Writes(); (n > 0) != tc.writes {
			t.Errorf("%d titles: %d writes, want some: %t", len(tc.keys), n, tc.writes)
		}
	}
	var browsable int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM catalog_titles WHERE browsable=1`).Scan(&browsable); err != nil || browsable != 3 {
		t.Errorf("%d of 3 titles are in the library, %v", browsable, err)
	}
}
