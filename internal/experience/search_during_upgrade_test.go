package experience

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// unprojectedLibraries are plugins' libraries whose stored items an update has still to go
// through, until projected.
type unprojectedLibraries struct {
	fakePluginLibraries
	projected bool
	ranked    int
}

func (f *unprojectedLibraries) TitleProjectionReady(context.Context) bool { return f.projected }
func (f *unprojectedLibraries) SearchHasMatchingLevels(context.Context, core.Library, frontend.ItemQuery) (bool, error) {
	return true, nil
}
func (f *unprojectedLibraries) StoredPluginSearchRanks(context.Context, core.Library, string, frontend.ItemQuery, libraryfilter.PluginTitlePolicy) (core.StoredPluginSearchRank, []core.Title, bool, error) {
	f.ranked++
	return core.StoredPluginSearchRank{}, nil, f.projected, nil
}

// While an update has still to go through the items of a plugin's library, a search is
// answered as the previous release answered it. In Vela it was refused until then.
func TestSearchAnswersBeforeAnUpdateHasReadThePluginsItems(t *testing.T) {
	for _, protocol := range []core.Protocol{"vela", "jellyfin", "plex", "dlna"} {
		t.Run(string(protocol), func(t *testing.T) {
			ctx := core.WithSearchLocalOnly(t.Context())
			cat, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cat.Close)
			film := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Pine Harbour", Year: 2020, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
			if err := cat.UpsertTitle(ctx, film, true); err != nil {
				t.Fatal(err)
			}
			viewer := &core.User{ID: 1, IsOwner: true}
			plugins := &unprojectedLibraries{fakePluginLibraries: fakePluginLibraries{libs: []core.Library{
				{ID: 1, Source: core.LibraryBuiltin, MediaType: core.TypeMovie},
				{ID: 40, Name: "Songs", Source: core.LibraryPlugin, PluginID: "songs", KindKey: "song"},
			}}}
			service, err := NewService(ServiceDeps{
				Active:     func(context.Context, int64) (*core.User, error) { return viewer, nil },
				Libraries:  []Library{{ID: 1, Type: core.TypeMovie}},
				Visibility: Visibility{GetTitle: cat.CachedGet, SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
				Search:     Search{Catalog: cat.Search, Details: cat.SearchDetails},
				Get: func(ctx context.Context, _ *core.User, k core.RatingKey) (*core.Title, error) {
					return cat.CachedGet(ctx, k)
				},
				Children: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) { return nil, nil },
				State:    serviceState{}, Rows: &RowsService{}, Protocol: protocol,
				PluginLibraries: plugins, StoredRootSearchPage: cat.StoredRootSearchPage, StoredSearchReady: cat.StoredSearchReady,
				LibraryPresentation: func(_ core.Presentations, typ core.MediaType) (core.MediaType, string, bool) { return typ, "", true },
				PageExclusions: func(context.Context, *core.User, core.MediaType) LibraryPageExclusions {
					return LibraryPageExclusions{}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, plugins.projected = range []bool{false, true} {
				page, err := service.Search(ctx, viewer, core.Device{}, "pine", frontend.ItemQuery{Limit: 10})
				if err != nil || len(page.Page.Items) != 1 || page.Page.Items[0].Key != film.Key {
					t.Errorf("the plugin's items read %v: %+v, %v", plugins.projected, page.Page.Items, err)
				}
				// Inside the plugin's library, too.
				if _, err := service.Search(ctx, viewer, core.Device{}, "pine", frontend.ItemQuery{Limit: 10, SearchView: "40"}); err != nil {
					t.Errorf("in the plugin's library, its items read %v: %v", plugins.projected, err)
				}
			}
			if plugins.ranked < 4 {
				t.Fatal("the plugin's library was not asked")
			}
		})
	}
}
