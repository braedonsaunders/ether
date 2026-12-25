package personalize

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A row of a Home from before keeps its name for as long as the owner's layout has it as it
// was, wherever it stands. One that was removed, hidden, changed or taken from the viewer has
// none, or another.
func TestShownHomeRows(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Collections = &scriptedCollections{rows: map[string]core.CollectionRow{}} })
	saved := mustSavePage(t, h.e, rpage(core.PageHome,
		prow(KindContinue, core.PlacementPinned, 1), prow(KindCollectionPrefix+"6", core.PlacementPinned, 2),
		prow(KindCollectionPrefix+"7", core.PlacementPinned, 3), prow(KindTrending, core.PlacementPinned, 4)))
	own := saved.Rows[3].ID // the apps know it by its id when it isn't the plain row of its source
	ids := []string{"home.continue", "collection.6", "collection.7", "home.trending", "home." + own, "home.rnothere", "somebody.else"}
	u, friend := &core.User{ID: 1, IsOwner: true}, &core.User{ID: 2}
	names := h.e.ShownHomeRows(t.Context(), u, ids)
	for _, id := range ids[:5] {
		if names[id] == "" {
			t.Errorf("%s is on the page and has no name: %v", id, names)
		}
	}
	for _, id := range ids[5:] {
		if names[id] != "" {
			t.Errorf("%s is not on the page and has a name", id)
		}
	}
	for _, tc := range []struct {
		name  string
		edit  func(*core.RowPage)
		of    *core.User
		other []string // rows that are not as they were
	}{
		{"moved", func(p *core.RowPage) {
			p.Rows[1].Placement.Position, p.Rows[2].Placement.Position = 3, 2
			p.Rows[1], p.Rows[2] = p.Rows[2], p.Rows[1]
		}, u, nil},
		{"a new row", func(p *core.RowPage) {
			p.Rows = append(p.Rows, prow(KindCollectionPrefix+"8", core.PlacementPinned, 5))
		}, u, nil},
		{"removed", func(p *core.RowPage) { p.Rows = slices.Delete(p.Rows, 1, 2) }, u, []string{"collection.6"}},
		{"Continue Watching removed", func(p *core.RowPage) { p.Rows = slices.Delete(p.Rows, 0, 1) }, u, []string{"home.continue"}},
		{"hidden", func(p *core.RowPage) { p.Rows[1].Placement.Mode = core.PlacementHide }, u, []string{"collection.6"}},
		{"another name", func(p *core.RowPage) { p.Rows[1].Name = "Other" }, u, []string{"collection.6"}},
		{"another library", func(p *core.RowPage) { p.Rows[3].Scope.Libraries = []core.LibraryID{core.LibraryMovies} }, u, []string{"home.trending", "home." + own}},
		{"for the other one only", func(p *core.RowPage) {
			p.Rows[1].Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{2}}
		}, u, []string{"collection.6"}},
		{"for the other one only, as they see it", func(p *core.RowPage) {
			p.Rows[1].Placement.Audience = core.Audience{Mode: core.AudienceOnly, Viewers: []int64{2}}
		}, friend, nil},
	} {
		before := h.e.ShownHomeRows(t.Context(), tc.of, ids)
		page := clonePage(saved)
		tc.edit(&page)
		mustSavePage(t, h.e, page)
		now := h.e.ShownHomeRows(t.Context(), tc.of, ids)
		var other []string
		for _, id := range ids {
			if now[id] != before[id] {
				other = append(other, id)
			}
		}
		if !slices.Equal(other, tc.other) {
			t.Errorf("%s: %v are not as they were, want %v", tc.name, other, tc.other)
		}
		mustSavePage(t, h.e, clonePage(saved))
	}
}
