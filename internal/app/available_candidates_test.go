package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The rows of Home are chosen among many more titles than are shown. Where no rule hides
// any of them, none is read to find that out.
func TestCandidatesAreNotReadWhereNothingIsHidden(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		want int
		read bool
	}{
		{"nothing is hidden", "", 2, false},
		{"only what is out at home", config.ModeDigital, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			cat, err := catalog.New(db, nil, config.Catalog{ReleaseMode: tc.mode}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cat.Close)
			titles := []core.Title{
				{Key: core.MovieKey(1), IDs: core.IDs{TMDB: 1}, Type: core.TypeMovie, Title: "One"},
				{Key: core.MovieKey(2), IDs: core.IDs{TMDB: 2}, Type: core.TypeMovie, Title: "Two"},
			}
			ctx, stats := store.WithQueryStats(t.Context())
			left := (&App{catalog: cat}).availableCandidates(ctx, titles)
			if len(left) != tc.want || stats.Queries() > 0 != tc.read {
				t.Errorf("%d titles are left after %d questions, want %d", len(left), stats.Queries(), tc.want)
			}
		})
	}
}
