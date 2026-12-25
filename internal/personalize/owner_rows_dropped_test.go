package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Every collection that changes drops the placed rows of all pages, and after a start one
// after the other is refreshed. A page that reads its rows meanwhile has them, or says that
// they could not be read. It never passes for a whole page without them.
func TestPageNeverLosesPlacedRowsToAChangedCollection(t *testing.T) {
	h, _, movies := ownerSectionHarness(t)
	warmMovies(t, movies, testNow)
	viewer := &core.User{ID: 1, IsOwner: true}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				h.e.InvalidateOwnerRows()
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	for range 500 {
		var work frontend.HomeWork
		ctx := work.Observe(core.WithPublishedCollectionReads(context.Background()))
		hc := hubContext(testNow, core.DeviceTV)
		hc.SectionID = int(core.LibraryMovies)
		plan := h.e.planFor(ctx, viewer.ID, h.e.sectionFor(core.TypeMovie, hc))
		rows, _ := h.e.ownerRows(ctx, viewer, hc, core.TypeMovie, plan, false, nil)
		if len(rows) == 0 && !work.Pending() {
			t.Fatal("the page has lost its placed row, and passes for whole")
		}
	}
}
