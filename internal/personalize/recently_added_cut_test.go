package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Sixty new films that hardly anybody knows are newer than what the other libraries got.
// They come off the joined Recently Added row in the end, so they must not fill it before:
// the row shows what is left of all libraries, the newest first. A film in another language
// than the viewer's comes off as well.
func TestRecentlyAddedShowsEveryLibraryBehindUnknownFilms(t *testing.T) {
	added := func(key core.RatingKey, typ core.MediaType, title string, votes, days int) core.Title {
		return core.Title{Key: key, Type: typ, Title: title, Language: "en", VoteCount: votes, Released: testNow.AddDate(0, 0, -days), AddedAt: testNow.AddDate(0, 0, -days),
			PosterPath: "/p.jpg", BackdropPath: "/b.jpg", Genres: []string{"Drama"}}
	}
	libraries := map[core.LibraryID][]core.Title{
		1: {},
		2: {added(core.ShowKey(9001), core.TypeShow, "Series", 3000, 900)},
		3: {added(core.MovieKey(9101), core.TypeMovie, "Own file 1", 2600, 300), added(core.MovieKey(9102), core.TypeMovie, "Own file 2", 1300, 7000)},
	}
	for i := range 60 {
		libraries[1] = append(libraries[1], added(core.MovieKey(int64(9200+i)), core.TypeMovie, "Unknown", i%5, i/10))
	}
	libraries[1] = append(libraries[1], added(core.MovieKey(9300), core.TypeMovie, "Known", 1500, 20))
	h := newHarness(t, func(o *Options) {
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Caps: []string{core.CapMovies, core.CapAdded}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Caps: []string{core.CapEpisodes, core.CapAdded}},
				{ID: 3, Name: "My own files", Caps: []string{core.CapMovies, core.CapEpisodes, core.CapAdded}, Local: true},
			}
		}
		o.BrowsePageLibrary = func(_ context.Context, id core.LibraryID, q core.BrowseQuery) (core.Page, error) {
			if q.Sort != core.SortAdded {
				return core.Page{}, nil
			}
			return core.Page{Items: append([]core.Title(nil), libraries[id]...)}, nil
		}
	})
	viewer := core.User{ID: 1}
	recent := prow(KindRecentlyAdded, core.PlacementPinned, 1)
	page := rpage(core.PageHome, recent)
	page.ListOrder = true
	mustSavePage(t, h.e, page)
	h.rebuild(viewer)
	for _, limit := range []int{12, core.MaxPageRows} {
		hubs, err := h.e.HomeHubs(t.Context(), &viewer, limit)
		if err != nil {
			t.Fatal(err)
		}
		hubs, err = h.e.FinalizeHome(t.Context(), &viewer, core.HubContext{Now: testNow}, "home", hubs)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, hub := range hubs {
			for _, title := range hub.Items {
				got = append(got, title.Title)
			}
		}
		if want := []string{"Known", "Own file 1", "Series", "Own file 2"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
			t.Errorf("limit %d: %q, want %q", limit, got, want)
		}
	}
}
