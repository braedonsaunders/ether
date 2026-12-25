package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

type scopedRowCollections struct {
	collections.Service
	specs map[string]*core.CollectionSpec
}

func (s *scopedRowCollections) EtherRowSpec(_ context.Context, id string) *core.CollectionSpec {
	return s.specs[id]
}

func TestApplyEtherCollectionsPluginShelfContentScope(t *testing.T) {
	const plugin, shelf, lib = "plugin.example", "featured", core.LibraryID(42)
	cs := &scopedRowCollections{specs: map[string]*core.CollectionSpec{
		shelfCollectionID(plugin, shelf): {
			MediaType: "mixed", ContentScope: []string{"movie", "show"}, Sort: "source",
			Sources: []core.CollectionSource{{Kind: collections.EtherRowSource(SourceShelf), List: plugin}},
		},
		etherRowCollectionID(KindTrending): {
			MediaType: "movie", ContentScope: []string{"movie"}, Sort: "source",
			Sources: []core.CollectionSource{{Kind: collections.EtherRowSource(KindTrending)}},
		},
	}}
	e := &Engine{opts: Options{
		Collections: cs,
		PageLibraries: func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{{ID: lib, PluginID: plugin, Shelves: []core.ParamOption{{Value: shelf}}}}
		},
	}, log: quietLogger()}
	own := core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, ItemRef: core.NewItemRef(plugin, "film", "1")}
	other := core.Title{Key: core.PluginKey(2), Type: core.TypeMovie, ContentKind: core.PluginMediaType("other.example", "film")}
	movie := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie}
	rows := []core.HomeRow{
		{HubID: "plugin:42:shelf:featured", Kind: SourceShelf, Library: lib, Items: []core.Title{own, other}},
		{HubID: "trending", Kind: KindTrending, Items: []core.Title{own, other, movie}},
	}
	pl := &pagePlan{page: core.RowPage{Key: core.LibraryPage(lib, "featured")}}
	got := e.applyEtherCollections(t.Context(), pl, nil, core.HubContext{Now: testNow}, rows)
	for i, want := range []core.RatingKey{own.Key, movie.Key} {
		if row := got[i]; len(row.Items) != 1 || row.Items[0].Key != want || row.Hub.ItemCount != 1 || !row.Hub.CollectionEdited {
			t.Errorf("row %s = %+v, want one filtered item %s", row.HubID, row, want)
		}
	}
}

// Films and shows are what a built-in row has by default. In a plugin's own library that
// takes nothing away, and what the owner set for the row still counts.
func TestApplyEtherCollectionsPluginLibraryRow(t *testing.T) {
	continued := &core.CollectionSpec{MediaType: "mixed", ContentScope: []string{"movie", "show"}, Sort: "source",
		Sources: []core.CollectionSource{{Kind: collections.EtherRowSource(KindContinue)}}}
	const list = "plugin:plugin.example/clips"
	e := &Engine{opts: Options{Collections: &scopedRowCollections{specs: map[string]*core.CollectionSpec{
		etherRowCollectionID(KindContinue): continued,
		etherRowCollectionID(list):         {MediaType: "mixed", ContentScope: []string{"movie", "show"}, Sort: "source", Sources: []core.CollectionSource{{Kind: "ether-row:elsewhere"}}},
	}}}, log: quietLogger()}
	pl := &pagePlan{page: core.RowPage{Key: core.LibraryPage(42, "recommended")}}
	items := []core.Title{
		{Key: core.PluginKey(1), Type: core.TypeMovie, ContentKind: core.PluginMediaType("plugin.example", "clip")},
		{Key: core.PluginKey(2), Type: core.TypeMovie, ContentKind: core.PluginMediaType("plugin.example", "clip")},
	}
	for _, tc := range []struct {
		hub         string
		limit, want int
	}{{"plugin:42:continue", 0, 2}, {"plugin:42:tab:recommended:continue", 0, 2}, {"plugin:42:continue", 1, 1}, {"home.continue", 0, 0}, {list, 0, 0}} {
		continued.Limit = tc.limit
		kind := KindContinue
		if tc.hub == list {
			kind = list
		}
		rows := e.applyEtherCollections(t.Context(), pl, nil, core.HubContext{Now: testNow}, []core.HomeRow{{HubID: tc.hub, Kind: kind, Items: items}})
		if got := len(rows[0].Items); got != tc.want {
			t.Errorf("%s with limit %d has %d items, want %d", tc.hub, tc.limit, got, tc.want)
		}
	}
	if len(continued.ContentScope) != 2 {
		t.Errorf("the saved row changed: %q", continued.ContentScope)
	}
}
