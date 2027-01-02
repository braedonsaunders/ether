package app

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
)

// The owner saves a setting, a library's rule or somebody else's limits. The next Vela Home is
// the one from before all the same, without a film that the change hides, and new rows are made
// behind it. A new film tells one from the other: the rows from before don't have it yet.
func TestVelaSavedRowsStayAfterAChangedSetting(t *testing.T) {
	setting := func(change func(*config.Config)) func(*testing.T, *velaSavedRows) {
		return func(t *testing.T, w *velaSavedRows) {
			t.Helper()
			if err := w.a.cfg.Update(func(c *config.Config) error { change(c); return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(*testing.T, *velaSavedRows)
		hides  bool
	}{
		"a setting without a meaning for Home": {change: setting(func(c *config.Config) { c.Server.LogLevel = "debug" })},
		"how titles are shown":                 {change: setting(func(c *config.Config) { c.Posters.Generation++ })},
		"which titles there are":               {change: setting(func(c *config.Config) { c.Catalog.HideFranchiseCollections = !c.Catalog.HideFranchiseCollections })},
		"somebody else's limits": {change: func(t *testing.T, w *velaSavedRows) {
			t.Helper()
			if err := w.a.safety.Put(t.Context(), w.viewer.ID+40, safety.Policy{BlockedGenres: []string{"Horror"}}); err != nil {
				t.Fatal(err)
			}
		}},
		"a rule of the library": {hides: true, change: func(t *testing.T, w *velaSavedRows) {
			t.Helper()
			if err := w.a.libraries.SetRules(t.Context(), core.LibraryMovies, []core.LibraryExclusion{hideGenre("movie", "Horror")}, "show"); err != nil {
				t.Fatal(err)
			}
			if err := w.a.refreshLibraryPolicies(t.Context()); err != nil { // as the console does
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newVelaSavedRows(t)
			horror := w.add(2)
			horror.Genres = []string{"Horror"}
			if err := w.a.catalog.UpsertTitle(t.Context(), horror, true); err != nil {
				t.Fatal(err)
			}
			w.save(t)
			if got := w.open().names(rowAdded); len(got) != 6 {
				t.Fatalf("at first there are %v", got)
			}
			w.add(9)
			tc.change(t, w)
			got := w.open().names(rowAdded)
			if !slices.Contains(got, "Film 01") || slices.Contains(got, "Film 02") == tc.hides {
				t.Errorf("the first opening after it has %v", got)
			}
			if slices.Contains(got, "Film 09") {
				t.Error("the first opening after it waited for new rows")
			}
			w.settle(t)
			got = w.open().names(rowAdded)
			if !slices.Contains(got, "Film 09") || slices.Contains(got, "Film 02") == tc.hides {
				t.Errorf("the second opening has %v", got)
			}
		})
	}
}
