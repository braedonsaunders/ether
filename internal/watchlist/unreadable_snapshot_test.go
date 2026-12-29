package watchlist

// H17: a complete snapshot that observed entries but read none of them is
// a failed sync, never an empty watchlist.

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRequireUsableSnapshotRejectsAllUnreadable(t *testing.T) {
	bad := core.WatchlistSnapshot{Complete: true, Observed: 3}
	if err := requireUsableSnapshot(bad); err == nil {
		t.Fatal("observed-but-nothing-readable snapshot accepted")
	}
	empty := core.WatchlistSnapshot{Complete: true, Observed: 0}
	if err := requireUsableSnapshot(empty); err != nil {
		t.Fatalf("readable empty watchlist refused: %v", err)
	}
	readOnly := core.WatchlistSnapshot{Complete: true, Observed: 2,
		Unidentified: []core.Title{{Type: core.TypeMovie, Title: "No TMDB id yet"}}}
	if err := requireUsableSnapshot(readOnly); err != nil {
		t.Fatalf("read-but-unidentified entries refused: %v", err)
	}
	titled := core.WatchlistSnapshot{Complete: true, Observed: 1,
		Titles: []core.Title{{Key: core.MovieKey(1)}}}
	if err := requireUsableSnapshot(titled); err != nil {
		t.Fatalf("titled snapshot refused: %v", err)
	}
}
