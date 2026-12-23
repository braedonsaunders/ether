package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestUpcomingEventsRowOptions(t *testing.T) {
	h := newHarness(t, nil)
	ctx, hc := context.Background(), hubContext(testNow, core.DeviceTV)
	u1, u2 := &core.User{ID: 1}, &core.User{ID: 2}

	if _, ok := h.e.HomeRowOptions(ctx, u1, hc, core.UpcomingEvents); ok {
		t.Fatal("default Home shows Upcoming events, want it to be added by the owner")
	}

	doc := rpage(core.PageHome, prow(KindTrending, core.PlacementAuto, 0), prow(core.UpcomingEvents, core.PlacementAuto, 0))
	doc.Rows[1].Source.Params = map[string]string{core.UpcomingEventsDays: "3", core.UpcomingEventsLeagues: "NFL, UFC", core.UpcomingEventsFavorites: "true"}
	viewerOverride(&doc, u2.ID, doc.Rows[1].ID, core.PlacementHide, 0)
	mustSavePage(t, h.e, doc)

	options, ok := h.e.HomeRowOptions(ctx, u1, hc, core.UpcomingEvents)
	if !ok || options[core.UpcomingEventsDays] != "3" || options[core.UpcomingEventsLeagues] != "NFL, UFC" || options[core.UpcomingEventsFavorites] != "true" {
		t.Fatalf("options = %v, %t", options, ok)
	}
	if !h.e.HomeRowEnabled(ctx, u1, hc, core.UpcomingEvents) {
		t.Error("a row with options is not enabled")
	}
	if _, ok := h.e.HomeRowOptions(ctx, u2, hc, core.UpcomingEvents); ok {
		t.Error("the row shows for a viewer it is hidden from")
	}

	info, ok := h.e.sourceInfo(core.UpcomingEvents)
	if !ok {
		t.Fatal("Upcoming events is not offered")
	}
	if err := info.ValidateParams(options); err != nil {
		t.Error(err)
	}
	if info.ValidateParams(map[string]string{core.UpcomingEventsDays: "15"}) == nil {
		t.Error("15 days ahead was accepted")
	}
}

// Events belong to no library, so a scope left on the row must not hide it,
// and the preview says who fills the row instead of calling it empty.
func TestUpcomingEventsRowScopeAndPreview(t *testing.T) {
	h := newHarness(t, nil)
	ctx, hc := context.Background(), hubContext(testNow, core.DeviceTV)
	viewer := &core.User{ID: 1, Username: "mia"}
	h.users.users = []core.User{*viewer}
	doc := rpage(core.PageHome, prow(core.UpcomingEvents, core.PlacementPinned, 1))
	doc.Rows[0].Scope.Libraries = []core.LibraryID{7}
	if _, ok := compilePage(doc, true, viewer.ID, nil).bySrc[core.UpcomingEvents]; !ok {
		t.Error("a library scope unbinds the row")
	}
	doc.Rows[0].Scope.Libraries = nil
	mustSavePage(t, h.e, doc)
	if _, ok := h.e.HomeRowOptions(ctx, viewer, hc, core.UpcomingEvents); !ok {
		t.Error("the saved row is not active")
	}
	preview, err := h.e.PreviewPage(ctx, viewer, core.PageHome, core.PagePreviewRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range preview.Rows {
		if row.RowID == doc.Rows[0].ID {
			if !row.Ghost || row.HiddenCode != "plex_only" || row.HiddenReason == "" {
				t.Errorf("preview row = ghost %t, %q %q", row.Ghost, row.HiddenCode, row.HiddenReason)
			}
			return
		}
	}
	t.Errorf("preview has no Upcoming events row: %+v", preview.Rows)
}
