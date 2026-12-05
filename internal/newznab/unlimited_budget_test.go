package newznab

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestUnlimitedDailyLimitBypassesAssumedBudgetAndSpeculativeShare(t *testing.T) {
	db := store.OpenTest(t)
	m := NewManager(db, []config.Indexer{{
		ID:                  "unlimited-ix",
		Name:                "DrunkenSlug",
		URL:                 "https://indexer.example",
		APIKey:              "key",
		Enabled:             true,
		DailyLimit:          0,
		UnlimitedDailyLimit: true,
	}}, Options{})
	c := m.clients[0]

	// Spend past AssumedDailyLimit (1000) in both warmup and background feed
	// contexts: an explicitly unlimited indexer must not be throttled by
	// AssumedDailyLimit or ErrSpeculativeShare.
	warmupCtx := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeWarmup))
	feedCtx := core.WithUnattendedSearch(core.WithIndexerPurpose(context.Background(), core.IndexerPurposeFeed))

	for i := 0; i < config.AssumedDailyLimit+50; i++ {
		if err := c.reserve(warmupCtx, "hit"); err != nil {
			t.Fatalf("warmup reserve %d failed on unlimited indexer: %v", i, err)
		}
		if err := c.reserve(feedCtx, "hit"); err != nil {
			t.Fatalf("background feed reserve %d failed on unlimited indexer: %v", i, err)
		}
	}
}
