package plex

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// liveMustCome only ends a test that hangs. The first search asks for the index
// and the first guide for its snapshot; both are made beside the requests, and
// how long that takes says nothing about whether it works.
const liveMustCome = time.Minute

// waitForLiveSearch searches until the channel index is whole. Until then a
// search has to answer with what there is, never with an error.
func waitForLiveSearch(t *testing.T, search frontend.LiveTVSearch, viewer *core.Viewer, query string) {
	t.Helper()
	for deadline := time.Now().Add(liveMustCome); ; {
		found, err := search.SearchLiveTV(context.Background(), viewer, query, 10)
		if err != nil {
			t.Fatal(err)
		}
		if !found.Partial {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("search index did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
