package newznab

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSearchErrorClassification(t *testing.T) {
	budget := fmt.Errorf("budget: %w", core.ErrBudgetExhausted)
	foreground := fmt.Errorf("foreground: %w", core.ErrForegroundOnly)
	release := core.Release{Name: "available", Size: 10}
	type outcome = searchOutcome
	tests := []struct {
		name      string
		slots     []outcome
		want      error
		wantCount int
	}{
		{"empty success then budget", []outcome{{}, {err: budget}}, core.ErrSourceUnavailable, 0},
		{"budget then empty success", []outcome{{err: budget}, {}}, core.ErrSourceUnavailable, 0},
		{"foreground then budget", []outcome{{err: foreground}, {err: budget}}, core.ErrForegroundOnly, 0},
		{"budget then foreground", []outcome{{err: budget}, {err: foreground}}, core.ErrForegroundOnly, 0},
		{"valid release and budget", []outcome{{results: []core.Release{release}}, {err: budget}}, nil, 1},
		{"all budget", []outcome{{err: budget}, {err: budget}}, core.ErrBudgetExhausted, 0},
		{"skipped and budget", []outcome{{skipped: true}, {err: budget}}, core.ErrBudgetExhausted, 0},
		{"all skipped", []outcome{{skipped: true}}, nil, 0},
		{"successful empty control", []outcome{{}}, nil, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, coverage := core.WithSearchCoverage(context.Background())
			got, err := classifySearchOutcomes(ctx, tc.slots)
			if !errors.Is(err, tc.want) || len(got) != tc.wantCount {
				t.Fatalf("got (%d, %v), want (%d, %v)", len(got), err, tc.wantCount, tc.want)
			}
			wantIncomplete := false
			for _, s := range tc.slots {
				wantIncomplete = wantIncomplete || (!s.skipped && s.err != nil)
			}
			if coverage.Incomplete() != wantIncomplete {
				t.Fatalf("incomplete=%v, want %v", coverage.Incomplete(), wantIncomplete)
			}
		})
	}

	got, err := classifySearchOutcomes(context.Background(), []searchOutcome{{}, {err: budget}})
	if !errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrBudgetExhausted) || len(got) != 0 {
		t.Fatalf("without coverage: results=%d err=%v, want source unavailable only", len(got), err)
	}
}

func TestManagerReusesSearchAndNZBAfterBudgetsExhausted(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f := newFakeIndexer(t, "")
	cfg := testConfig(f.server.URL)
	cfg.DailyLimit, cfg.DailyGrabs = 3, 1 // caps + search + one NZB
	opts := Options{Vault: &testVault{}}
	m := NewManager(db, []config.Indexer{cfg}, opts)
	req := core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	results, err := m.Search(ctx, req)
	if err != nil || len(results) == 0 {
		t.Fatalf("initial search: %v %v", results, err)
	}
	if _, err = m.FetchNZB(ctx, results[0]); err != nil {
		t.Fatal(err)
	}
	if !m.Clients()[0].Exhausted(ctx) {
		t.Fatal("test did not exhaust limits")
	}
	// Recreate the manager to prove stored titles remain playable
	// after a server restart, with neither search nor download allowance left.
	m = NewManager(db, []config.Indexer{cfg}, opts)
	results, err = m.Search(ctx, req)
	if err != nil || len(results) == 0 {
		t.Fatalf("cached search was blocked by budgets: %v", err)
	}
	if b, err := m.FetchNZB(ctx, results[0]); err != nil || string(b) != fakeNZB {
		t.Fatalf("cached NZB: %v", err)
	}
	if _, err := m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Uncached"}); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("uncached search bypassed allowance: %v", err)
	}
}
