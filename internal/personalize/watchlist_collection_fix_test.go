package personalize

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type failingSecondCollection struct {
	mu      sync.Mutex
	rows    map[string]core.CollectionRow
	failIDs map[string]bool
	calls   map[string]int
}

func (f *failingSecondCollection) LayoutRow(_ context.Context, _ *core.User, _ core.HubContext, id string) (*core.CollectionRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[id]++
	if f.failIDs[id] {
		return nil, context.DeadlineExceeded
	}
	r, ok := f.rows[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := r
	return &cp, nil
}

func TestFetchOwnerRowsPartialFailurePreservesCacheAndRetriesQuickly(t *testing.T) {
	cols := &failingSecondCollection{
		rows:    map[string]core.CollectionRow{},
		failIDs: map[string]bool{},
	}
	h := newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		var picks1, picks2 []core.Title
		for j := 0; j < 4; j++ {
			picks1 = append(picks1, cat.titles[movieKey(8, j)])
			picks2 = append(picks2, cat.titles[movieKey(9, j)])
		}
		cols.rows["1"] = core.CollectionRow{CollectionID: "1", Hub: core.Hub{ID: "collection.1", Title: "Trending", Type: core.TypeMovie, Items: picks1}}
		cols.rows["152"] = core.CollectionRow{CollectionID: "152", Hub: core.Hub{ID: "collection.152", Title: "Watchlist TV", Type: core.TypeMovie, Items: picks2}}
		o.Collections = cols
	})
	ctx := context.Background()
	p := core.RowPage{
		Key:       core.PageHome,
		ListOrder: true,
		Rows: []core.Row{
			prow(KindCollectionPrefix+"152", core.PlacementAuto, 0),
			prow(KindCollectionPrefix+"1", core.PlacementAuto, 0),
		},
	}
	mustSavePage(t, h.e, p)
	u := core.User{ID: 1, IsOwner: true}
	h.rebuild(u)

	// 1) Initial load succeeds with both collections.
	hc := hubContext(testNow, core.DeviceDesktop)
	hubs, err := h.e.HomeHubsFor(ctx, &u, hc, 12)
	if err != nil {
		t.Fatal(err)
	}
	if !hasHub(hubs, "collection.152") || !hasHub(hubs, "collection.1") {
		t.Fatalf("initial Home missing collections: %v", hubIDs(hubs))
	}

	// 2) Advance past ownerRowsTTL; collection 152 transiently times out while 1 succeeds.
	cols.mu.Lock()
	cols.failIDs["152"] = true
	cols.mu.Unlock()
	t2 := testNow.Add(ownerRowsTTL + time.Second)
	h.clock.Set(t2)
	_, _ = h.e.HomeHubsFor(ctx, &u, hubContext(t2, core.DeviceDesktop), 12)
	deadline := time.Now().Add(2 * time.Second)
	for {
		cols.mu.Lock()
		n := cols.calls["152"]
		cols.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for background owner refresh")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)

	// Previously cached collection.152 must NOT be dropped during partial failure.
	hubs, err = h.e.HomeHubsFor(ctx, &u, hubContext(t2.Add(time.Second), core.DeviceDesktop), 12)
	if err != nil {
		t.Fatal(err)
	}
	if !hasHub(hubs, "collection.152") {
		t.Fatalf("partial failure dropped cached collection.152: %v", hubIDs(hubs))
	}

	// 3) Advance just past ownerRowsRetryTTL (15s, far less than 5m); collection 152 recovers and retries.
	cols.mu.Lock()
	cols.failIDs["152"] = false
	beforeCalls := cols.calls["152"]
	cols.mu.Unlock()
	t3 := t2.Add(ownerRowsRetryTTL + time.Second)
	h.clock.Set(t3)
	_, _ = h.e.HomeHubsFor(ctx, &u, hubContext(t3, core.DeviceDesktop), 12)
	deadline = time.Now().Add(2 * time.Second)
	for {
		cols.mu.Lock()
		n := cols.calls["152"]
		cols.mu.Unlock()
		if n > beforeCalls {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("partial entry did not retry after ownerRowsRetryTTL")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type fakeEtherCollections struct {
	mu    sync.Mutex
	specs map[string]*core.CollectionSpec
}

func (f *fakeEtherCollections) LayoutRow(context.Context, *core.User, core.HubContext, string) (*core.CollectionRow, error) {
	return nil, core.ErrNotFound
}
func (f *fakeEtherCollections) RegisterEtherRow(core.RowSourceInfo, func(context.Context, *core.User, core.RowSource, string, core.CollectionSpec) ([][]core.Title, error)) error {
	return nil
}
func (f *fakeEtherCollections) EnsureEtherRow(_ context.Context, id, title string, src core.CollectionSource, desc, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.specs == nil {
		f.specs = map[string]*core.CollectionSpec{}
	}
	if _, exists := f.specs[id]; !exists {
		f.specs[id] = &core.CollectionSpec{ID: id, Name: title, Description: desc, MediaType: "mixed", Sources: []core.CollectionSource{src}, Sort: "source"}
	}
	return nil
}
func (f *fakeEtherCollections) EtherRowSpec(_ context.Context, id string) *core.CollectionSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.specs[id]
}
func (f *fakeEtherCollections) FilterEtherRow(_ context.Context, sp core.CollectionSpec, _ *core.User, _ time.Time, titles []core.Title) ([]core.Title, error) {
	var out []core.Title
	for _, t := range titles {
		if sp.MediaType == "show" && t.Type != core.TypeShow {
			continue
		}
		if sp.MediaType == "movie" && t.Type != core.TypeMovie {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

func TestRawEtherTitlesWatchlistFastPath(t *testing.T) {
	var extraCalls atomic.Int32
	var watchlistCalls atomic.Int32
	ec := &fakeEtherCollections{}
	show := core.Title{Key: core.ShowKey(249042), Type: core.TypeShow, Title: "Adolescence"}
	movie := core.Title{Key: core.MovieKey(1001), Type: core.TypeMovie, Title: "Movie One"}
	h := newHarness(t, func(o *Options) {
		o.Collections = ec
		o.ExtraHomeRows = func(context.Context, *core.User, core.HubContext, string, int) []core.Hub {
			extraCalls.Add(1)
			return nil
		}
		o.WatchlistHubs = func(_ context.Context, _ *core.User, _ []core.Row, _ int) ([]core.Hub, error) {
			watchlistCalls.Add(1)
			return []core.Hub{{ID: "watchlist", Title: "Watchlist", Items: []core.Title{movie, show}}}, nil
		}
	})
	u := &core.User{ID: 1, IsOwner: true}
	lists, err := h.e.rawEtherTitles(context.Background(), u, core.RowSource{Kind: KindWatchlist}, "", core.CollectionSpec{
		ID:        "152",
		Name:      "Watchlist TV",
		MediaType: "show",
	})
	if err != nil {
		t.Fatalf("rawEtherTitles(watchlist) err = %v", err)
	}
	if watchlistCalls.Load() != 1 {
		t.Fatalf("WatchlistHubs calls = %d, want 1", watchlistCalls.Load())
	}
	if extraCalls.Load() != 0 {
		t.Fatalf("rawEtherTitles(watchlist) unexpectedly ran full PreviewPage (ExtraHomeRows=%d)", extraCalls.Load())
	}
	if len(lists) != 1 || len(lists[0]) != 1 || lists[0][0].Key != show.Key {
		t.Fatalf("rawEtherTitles(watchlist) = %+v, want only filtered show %d", lists, show.Key)
	}
}
