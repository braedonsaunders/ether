package personalize

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// keptListCollections is a collection host with the readers
// collections.Service gives the engine: LayoutRow and LayoutSeasonalRow
// (the background publication's reads), LayoutPublishedRow (a synchronous
// read of what the host already holds, here a plugin list row's kept list)
// and LayoutRowInputRevision. Background reads block on gate, which opens
// only when the test ends, so a row on Home came from the published read.
type keptListCollections struct {
	mu         sync.Mutex
	rows       map[string]core.CollectionRow
	gate       chan struct{}
	background int      // background reads that got past the gate
	published  []string // ids read through LayoutPublishedRow
}

func (k *keptListCollections) row(id string) (*core.CollectionRow, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	row, ok := k.rows[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	row.CollectionID = id
	return &row, nil
}

func (k *keptListCollections) waitGate(ctx context.Context) error {
	select {
	case <-k.gate:
		k.mu.Lock()
		k.background++
		k.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (k *keptListCollections) LayoutRow(ctx context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	if err := k.waitGate(ctx); err != nil {
		return nil, err
	}
	return k.row(id)
}

func (k *keptListCollections) LayoutSeasonalRow(ctx context.Context, _ *core.User, _ core.HubContext, template string) (*core.CollectionRow, error) {
	if err := k.waitGate(ctx); err != nil {
		return nil, err
	}
	return k.row(seasonalTemplateRef + template)
}

func (k *keptListCollections) LayoutPublishedRow(_ context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	k.mu.Lock()
	k.published = append(k.published, id)
	k.mu.Unlock()
	return k.row(id)
}

// LayoutRowInputRevision gives every placed id a revision, so the seasonal
// slot stays placed and reaches the cold fill, which must skip it.
func (k *keptListCollections) LayoutRowInputRevision(_ context.Context, _ *core.User, id string) (string, error) {
	return id, nil
}

func (k *keptListCollections) reads() (background int, published []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.background, slices.Clone(k.published)
}

// A plugin list row placed on Home is on the viewer's FIRST Home read: on a
// fresh engine, right after a Designer change to the row, and for a viewer
// who never opened Home. The collection host serves the list it keeps, so
// the cold read must not wait for (or depend on) the background publication.
// A seasonal template slot keeps waiting for its publication.
func TestColdHomeServesKeptPluginListRow(t *testing.T) {
	const listKind = "plugin:streaming/netflix"
	action := core.PluginListRowID(listKind, map[string]string{"genre": "Action"})
	drama := core.PluginListRowID(listKind, map[string]string{"genre": "Drama"})
	const halloween = seasonalTemplateRef + "seasonal-halloween"
	const halloweenHub = "collection.home-holiday-seasonal-halloween"
	cols := &keptListCollections{rows: map[string]core.CollectionRow{}, gate: make(chan struct{})}
	want := map[string][]core.RatingKey{}
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		keep := func(id, hubID, name string, genre int) {
			var items []core.Title
			for j := 0; j < 6; j++ {
				item := cat.titles[movieKey(genre, j)]
				items = append(items, item)
				want[id] = append(want[id], item.Key)
			}
			cols.rows[id] = core.CollectionRow{Hub: core.Hub{ID: hubID, Title: name, Type: core.TypeMovie, Items: items}}
		}
		keep(action, action, "Latest Netflix Movies", 6)
		keep(drama, drama, "Latest Netflix Movies", 7)
		keep(halloween, halloweenHub, "Halloween", 8)
		o.Collections = cols
	})
	// Registered after the harness, so this runs before the engine closes.
	t.Cleanup(func() { close(cols.gate) })
	ctx := t.Context()
	owner := core.User{ID: 1, IsOwner: true}
	viewer := core.User{ID: 2}
	home := func(u core.User) []core.Hub {
		t.Helper()
		hubs, err := h.e.HomeHubsFor(ctx, &u, hubContext(testNow, core.DeviceTV), 12)
		if err != nil {
			t.Fatal(err)
		}
		return hubs
	}
	hubKeys := func(hubs []core.Hub, id string) ([]core.RatingKey, bool) {
		for _, hub := range hubs {
			if hub.ID == id {
				keys := make([]core.RatingKey, 0, len(hub.Items))
				for _, item := range hub.Items {
					keys = append(keys, item.Key)
				}
				return keys, true
			}
		}
		return nil, false
	}
	check := func(step string, hubs []core.Hub, id, gone string) {
		t.Helper()
		background, published := cols.reads()
		if background != 0 {
			t.Fatalf("%s: %d background reads finished before the assert", step, background)
		}
		got, ok := hubKeys(hubs, id)
		if !ok {
			t.Fatalf("%s: Home lacks plugin list row %s: %v", step, id, hubIDs(hubs))
		}
		if !slices.Equal(got, want[id]) {
			t.Fatalf("%s: plugin list row %s titles = %v, want the kept list %v", step, id, got, want[id])
		}
		if !slices.Contains(published, id) {
			t.Fatalf("%s: %s was not read through the published reader: %v", step, id, published)
		}
		if gone != "" {
			if _, ok := hubKeys(hubs, gone); ok {
				t.Fatalf("%s: Home still shows the replaced row %s", step, gone)
			}
		}
		for _, read := range published {
			if strings.HasPrefix(read, seasonalTemplateRef) {
				t.Fatalf("%s: cold Home read seasonal template %s synchronously", step, read)
			}
		}
		if _, ok := hubKeys(hubs, halloweenHub); ok {
			t.Fatalf("%s: cold Home served the seasonal template before its publication", step)
		}
	}

	list := prow(listKind, core.PlacementPinned, 1)
	list.Source.Params = map[string]string{"genre": "Action"}
	holiday := core.Row{ID: NewRowID(),
		Source: core.RowSource{Kind: core.RowSourceSeasonal, Seasonal: &core.SeasonalConfig{
			Holidays: []core.SeasonalHoliday{{ID: core.HolidayHalloween, Enabled: true}},
		}},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2, Audience: core.Audience{Mode: core.AudienceEveryone}},
	}
	page := mustSavePage(t, h.e, rpage(core.PageHome, list, holiday))
	if id := holiday.Source.Seasonal.Active(testNow).ID; id != core.HolidayHalloween {
		t.Fatalf("test needs Halloween active on %s, got %q", testNow.Format("2006-01-02"), id)
	}
	h.rebuild(owner)

	// A fresh engine: nothing published for any owner-row scope.
	check("first Home", home(owner), action, "")

	// A Designer change to the row's options is a new owner-row scope.
	changed := clonePage(page)
	for i := range changed.Rows {
		if changed.Rows[i].ID == list.ID {
			changed.Rows[i].Source.Params = map[string]string{"genre": "Drama"}
		}
	}
	mustSavePage(t, h.e, changed)
	check("after a Designer change", home(owner), drama, action)

	// A viewer who never opened Home.
	check("new viewer", home(viewer), drama, action)
}
