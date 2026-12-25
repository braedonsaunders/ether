package newznab

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A search told to skip an indexer (a background probe whose feed already
// covers it) sends that indexer nothing and records no search for it.
func TestManagerSearchSkipsIndexers(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, b := newFakeIndexer(t, ""), newFakeIndexer(t, "")
	ca, cb := testConfig(a.server.URL), testConfig(b.server.URL)
	ca.ID, ca.Name, cb.ID, cb.Name = "a", "A", "b", "B"
	m := NewManager(db, []config.Indexer{ca, cb}, Options{Vault: &testVault{}})
	var events []string
	m.Subscribe(func(e Event) { events = append(events, e.Indexer) })
	skipID := m.Clients()[1].indexerID()
	req := core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	if _, err := m.Search(core.WithIndexerSkip(ctx, map[string]bool{skipID: true}), req); err != nil {
		t.Fatal(err)
	}
	if len(b.hits) != 0 || len(a.hits) == 0 {
		t.Fatalf("hits a=%v b=%v, want only a", a.hits, b.hits)
	}
	if len(events) != 1 || events[0] != "A" {
		t.Fatalf("events %v, want one search for A", events)
	}
}

// A search told to ask one indexer sends no other anything, and what the
// others would have answered says nothing about it: neither one that is down
// nor one that has nothing. An indexer that is switched off or gone answers
// with nothing, completely.
func TestManagerSearchOnlyOneIndexer(t *testing.T) {
	for _, tc := range []struct {
		only, mode string // mode: how the other indexer answers
		off, asked bool
		whole      bool
	}{
		{only: "a", asked: true, whole: true},
		{only: "a", mode: "limit", asked: true, whole: true},
		{only: "a", off: true, whole: true},
		{only: "gone", mode: "limit", whole: true},
		{mode: "limit", asked: true},
	} {
		a, b := newFakeIndexer(t, ""), newFakeIndexer(t, tc.mode)
		ca, cb := testConfig(a.server.URL), testConfig(b.server.URL)
		ca.ID, ca.Name, cb.ID, cb.Name = "a", "A", "b", "B"
		ca.Enabled = !tc.off
		m := NewManager(store.OpenTest(t), []config.Indexer{ca, cb}, Options{Vault: &testVault{}})
		ctx, coverage := core.WithSearchCoverage(t.Context())
		if tc.only != "" {
			ctx = core.WithOnlyIndexer(ctx, tc.only)
		}
		rows, err := m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999})
		if err != nil || (len(rows) > 0) != tc.asked || (len(a.hits) > 0) != tc.asked || (len(b.hits) > 0) != (tc.only == "") || coverage.Incomplete() == tc.whole {
			t.Errorf("%+v: %d rows, %v, hits %v and %v, incomplete %v", tc, len(rows), err, a.hits, b.hits, coverage.Incomplete())
		}
	}
}
