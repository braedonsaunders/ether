package experience

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Jellyfin Web's studio page asks for every recursive item with no type. In a
// show library that expanded each matching series into its seasons and
// episodes and ran past the deadline; it lists the series instead.
func TestFacetListingNarrowsToTitles(t *testing.T) {
	studio := frontend.ItemQuery{MediaBrowserTypes: true, Recursive: true, Filter: core.Filter{Studios: []string{"netflix"}}}
	if typ, ok := facetListingTypes(core.TypeShow, facetListingRequest(studio)); !ok || !slices.Equal(typ, []core.MediaType{core.TypeShow}) {
		t.Fatalf("show library = %v %v", typ, ok)
	}
	if typ, ok := facetListingTypes("", facetListingRequest(studio)); !ok || !slices.Equal(typ, []core.MediaType{core.TypeMovie, core.TypeShow}) {
		t.Fatalf("mixed library = %v %v", typ, ok)
	}
	if _, ok := facetListingTypes(core.TypeMovie, facetListingRequest(studio)); ok {
		t.Fatal("a movie library has nothing to expand")
	}
	for name, q := range map[string]frontend.ItemQuery{
		"typed":         {MediaBrowserTypes: true, Recursive: true, Types: []core.MediaType{core.TypeEpisode}, Filter: studio.Filter},
		"not recursive": {MediaBrowserTypes: true, Filter: studio.Filter},
		"no facet":      {MediaBrowserTypes: true, Recursive: true},
		"person":        {MediaBrowserTypes: true, Recursive: true, Filter: core.Filter{Person: 7}},
		"plex":          {Recursive: true, Filter: studio.Filter},
	} {
		if facetListingRequest(q) {
			t.Fatalf("%s: narrowed", name)
		}
	}
}

func TestFacetFilterDropped(t *testing.T) {
	asked := core.Filter{Studios: []string{"netflix"}}
	if !facetFilterDropped(asked, core.Filter{}) {
		t.Fatal("an undeclared studio must not list the whole plugin library")
	}
	if facetFilterDropped(asked, asked) {
		t.Fatal("a declared studio is applied by the plugin")
	}
	if !facetFilterDropped(core.Filter{Genres: []string{"35"}}, core.Filter{}) {
		t.Fatal("an undeclared genre must not list the whole plugin library")
	}
	if facetFilterDropped(core.Filter{}, core.Filter{}) {
		t.Fatal("no facet asked")
	}
}

// Asking for the books of one publisher must not add a comics library, which
// has books but no publisher.
func TestTypedStudioSkipsLibraryWithoutStudio(t *testing.T) {
	for _, hasStudio := range []bool{false, true} {
		plug := &fakePresentationPluginLibraries{
			fakePluginLibraries: fakePluginLibraries{libs: []core.Library{{
				ID: 9, Key: "plugin:community.books:comics", Name: "Comics",
				Source: core.LibraryPlugin, PluginID: "community.books", KindKey: "comics", MediaType: core.TypeMovie,
				Present: mediaBrowserPresentation("books", map[string]string{"volume": "Movie"}),
			}}},
			pres:  PluginPresentation{Studio: hasStudio},
			items: []core.Title{{Key: core.PluginKey(1), Type: core.TypeMovie, Title: "Volume 1"}},
		}
		svc, _ := peopleFixture()
		svc.d.PluginLibraries = plug
		svc.d.LibraryPresentation = func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) {
			return mt, "books", true
		}
		page, err := svc.LibraryItems(t.Context(), &core.User{ID: 1, IsOwner: true}, core.Device{}, "9", frontend.ItemQuery{
			MediaBrowserTypes: true, Recursive: true, Limit: 10,
			Types: []core.MediaType{core.TypeMovie}, Filter: core.Filter{Studio: "Doubleday"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if hasStudio != (len(plug.browseLog) > 0) || (!hasStudio && len(page.Items) != 0) {
			t.Fatalf("studio field %v: %d reads, items %+v", hasStudio, len(plug.browseLog), page.Items)
		}
	}
}
