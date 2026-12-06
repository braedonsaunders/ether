package newznab

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestConsoleMatchLeavesPrimaryAndDoesNotCacheSkippedAlternates(t *testing.T) {
	fake := newFakeIndexer(t, "emptyimdb")
	client := New(config.Indexer{ID: "source", URL: fake.server.URL, Enabled: true, DailyLimit: 10}, nil, Options{HTTPClient: fake.server.Client()})
	req := core.SearchRequest{Type: core.TypeMovie, Title: "Example", IDs: core.IDs{IMDB: "tt1234567"}}
	ctx, stop, _ := UntilConsoleMatch(t.Context(), func([]core.Release) bool { return true })
	ctx.Value(consoleFallbackKey{}).(consoleFallbacks).answered([]core.Release{{ID: "other-source"}})

	if _, err := client.Search(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("search after a match: %v", err)
	}
	stop()
	fake.mu.Lock()
	primary, alternates := fake.hits["movie"], fake.hits["search"]
	fake.mu.Unlock()
	if primary != 1 || alternates != 0 {
		t.Fatalf("wire requests after a match: %d primary, %d alternates", primary, alternates)
	}
	if got, err := client.Search(t.Context(), req); err != nil || len(got) == 0 {
		t.Fatalf("full search should still try alternates: %v, %v", got, err)
	}
}
