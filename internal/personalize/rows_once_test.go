package personalize

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

// storedCollections are collections whose titles are stored, but for the one named live.
type storedCollections struct {
	mu      sync.Mutex
	rows    []core.CollectionRow
	live    string
	page    []string // what pages have read
	behind  []string // what the build behind them has read
	reading func()   // runs in each read of a page
}

func (c *storedCollections) LayoutRowsMaterialized(_ context.Context, ids []string) bool {
	return !slices.Contains(ids, c.live)
}

func (c *storedCollections) row(id string) *core.CollectionRow {
	row := c.rows[slices.IndexFunc(c.rows, func(row core.CollectionRow) bool { return row.CollectionID == id })]
	return &row
}

func (c *storedCollections) LayoutPublishedRow(_ context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	if c.reading != nil {
		c.reading()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.page = append(c.page, id)
	return c.row(id), nil
}

func (c *storedCollections) LayoutRow(_ context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.behind = append(c.behind, id)
	return c.row(id), nil
}

func (c *storedCollections) HomeRows(context.Context, *core.User) ([]core.CollectionRow, error) {
	return nil, nil
}

// The first Home after a start reads its placed rows, and the build behind it only the one
// that has to be made anew. It begins when the page has its rows, and as it finds the same
// ones, it puts no page out of date.
func TestPlacedRowsAreReadOnce(t *testing.T) {
	cols := &storedCollections{live: "4"}
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		for id := range 6 {
			cols.rows = append(cols.rows, core.CollectionRow{CollectionID: fmt.Sprint(id + 1), Hub: core.Hub{
				ID: fmt.Sprintf("collection.%d", id+1), Title: fmt.Sprint("Row ", id+1), Type: core.TypeMovie,
				Items: []core.Title{cat.titles[movieKey(8, id)], cat.titles[movieKey(9, id)]}}})
		}
		o.Collections = cols
	})
	var page []core.Row
	for id := range 6 {
		page = append(page, prow(fmt.Sprint(KindCollectionPrefix, id+1), core.PlacementPinned, id+1))
	}
	mustSavePage(t, h.e, rpage(core.PageHome, page...))
	cols.reading = func() {
		time.Sleep(time.Millisecond) // time for the build behind it, if it doesn't wait
		cols.mu.Lock()
		defer cols.mu.Unlock()
		if len(cols.behind) > 0 {
			t.Errorf("the build behind the page read %q beside it", cols.behind)
		}
	}
	before := h.e.LayoutVersion()
	open := func(user int64) {
		t.Helper()
		ctx := reqmemo.With(core.WithPublishedCollectionReads(t.Context()))
		rows, _ := h.e.ownerRows(ctx, &core.User{ID: user}, hubContext(testNow, core.DeviceTV), "", h.e.planFor(ctx, user, surfHome), false, nil)
		if len(rows) != 6 {
			t.Fatalf("%d rows", len(rows))
		}
		if idle := h.e.BackgroundIdle(); idle != nil {
			<-idle
		}
	}
	open(7)
	slices.Sort(cols.page)
	if want := []string{"1", "2", "3", "4", "5", "6"}; !slices.Equal(cols.page, want) || !slices.Equal(cols.behind, []string{"4"}) {
		t.Errorf("the page read %q, the build behind it %q", cols.page, cols.behind)
	}
	if after := h.e.LayoutVersion(); after != before {
		t.Errorf("a build that found the same rows put every page out of date")
	}
	cols.reading = nil
	open(7)
	if len(cols.page) != 6 || len(cols.behind) != 1 {
		t.Errorf("the next page read them again: %q, %q", cols.page, cols.behind)
	}
	// Another viewer's are read for them: nothing is shared.
	open(8)
	if len(cols.page) != 12 {
		t.Errorf("another viewer: %q", cols.page)
	}
}

// sharingCollections notes which rows were asked for together, and which reads knew of it.
type sharingCollections struct {
	storedCollections
	together []string
	alone    []string
}

type sharedByTest struct{}

func (c *sharingCollections) ShareLayoutRows(ctx context.Context, _ time.Duration, _ *core.User, ids []string) context.Context {
	c.together = append(c.together, ids...)
	return context.WithValue(ctx, sharedByTest{}, true)
}

func (c *sharingCollections) NoteLayoutRows(ctx context.Context, _ []string) context.Context {
	return ctx
}

func (c *sharingCollections) LayoutMaterializedRow(ctx context.Context, _ *core.User, id string) (*core.CollectionRow, bool) {
	if ctx.Value(sharedByTest{}) == nil {
		c.alone = append(c.alone, id)
	}
	return c.row(id), true
}

// Vela reads its placed rows from their stored titles, and like the other apps it asks for
// what they have in common once, not for each row.
func TestVelaReadsWhatItsRowsShareOnce(t *testing.T) {
	cols := &sharingCollections{}
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		for id := range 6 {
			cols.rows = append(cols.rows, core.CollectionRow{CollectionID: fmt.Sprint(id + 1), Hub: core.Hub{
				ID: fmt.Sprintf("collection.%d", id+1), Title: fmt.Sprint("Row ", id+1), Type: core.TypeMovie,
				Items: []core.Title{cat.titles[movieKey(8, id)], cat.titles[movieKey(9, id)]}}})
		}
		o.Collections = cols
	})
	var page []core.Row
	for id := range 6 {
		page = append(page, prow(fmt.Sprint(KindCollectionPrefix, id+1), core.PlacementPinned, id+1))
	}
	mustSavePage(t, h.e, rpage(core.PageHome, page...))
	ctx := core.WithLocalResponse(core.WithLiveApp(t.Context(), "vela"))
	rows, _ := h.e.ownerRows(ctx, &core.User{ID: 7}, hubContext(testNow, core.DeviceTV), "", h.e.planFor(ctx, 7, surfHome), false, nil)
	if want := []string{"1", "2", "3", "4", "5", "6"}; len(rows) != 6 || !slices.Equal(cols.together, want) || len(cols.alone) != 0 {
		t.Errorf("%d rows, asked for together %q, alone %q", len(rows), cols.together, cols.alone)
	}
}
