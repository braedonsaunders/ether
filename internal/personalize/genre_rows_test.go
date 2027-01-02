package personalize

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

const (
	smallLibrary = core.LibraryID(10)
	heldWestern  = core.RatingKey(1_000_000_000_070_084) // not available yet
)

// genreHarness has 90 westerns, 60 of them anime. None of them is among the
// first titles of the general rows. The small library holds every other one.
func genreHarness(t *testing.T, mutate func(*Options)) *harness {
	return newHarness(t, func(o *Options) {
		cat := o.Catalog.(*fakeCatalog)
		for i := range 90 {
			western := core.Title{Key: core.MovieKey(int64(70001 + i)), Type: core.TypeMovie, Title: fmt.Sprint("Western ", i), Genres: []string{"Western"},
				Language: "en", ContentRating: "PG", Rating: 8, VoteCount: 4000 + i, Popularity: 1 + float64(i)/100, Released: testNow.AddDate(-20, 0, -i)}
			if i%3 != 0 {
				western.Keywords = []string{"anime"}
			}
			cat.add(western)
			fresh := western
			fresh.Key, fresh.Title, fresh.Released = core.MovieKey(int64(80001+i)), fmt.Sprint("New Western ", i), testNow.AddDate(0, 0, -100+i/3)
			cat.add(fresh)
		}
		for i := range 400 {
			cat.add(core.Title{Key: core.MovieKey(int64(90001 + i)), Type: core.TypeMovie, Title: fmt.Sprint("Hit ", i), Genres: []string{"Drama"},
				Language: "en", ContentRating: "PG", Rating: 8.5, VoteCount: 5000, Popularity: 200 + float64(i), Released: testNow.AddDate(0, 0, -1)})
		}
		caps := []string{core.CapCharts, core.CapTaste, core.CapMovies, core.CapReleased, core.CapCatalogue}
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Experience: "watch", Caps: caps},
				{ID: smallLibrary, Name: "Even", MediaType: core.TypeMovie, Experience: "watch", Caps: caps},
			}
		}
		o.LibrarySections = func(context.Context) map[int]core.MediaType {
			return map[int]core.MediaType{1: core.TypeMovie, 2: core.TypeShow, int(smallLibrary): core.TypeMovie}
		}
		o.LibraryMembers = func(_ context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, int64, bool, error) {
			members := map[core.RatingKey]bool{}
			for _, key := range keys {
				members[key] = key%2 == 0
			}
			return members, 1, id == smallLibrary, nil
		}
		o.BrowsePageLibrary = func(ctx context.Context, id core.LibraryID, q core.BrowseQuery) (core.Page, error) {
			all := q
			all.Limit = 0
			page, err := cat.Browse(ctx, all)
			page.Items = slices.DeleteFunc(page.Items, func(title core.Title) bool {
				return title.Key == heldWestern || id == smallLibrary && title.Key%2 != 0
			})
			page.Items = page.Items[:min(len(page.Items), q.Limit)]
			return page, err
		}
		if mutate != nil {
			mutate(o)
		}
	})
}

func genreRowOf(kind, genre string) core.Row {
	row := prow(kind, core.PlacementPinned, 1)
	row.Source.Params = map[string]string{"genre": genre}
	return row
}

func TestRowsWithAGenreAreFilledFromIt(t *testing.T) {
	const blocked, watched = core.RatingKey(1_000_000_000_070_088), core.RatingKey(1_000_000_000_070_086)
	h := genreHarness(t, func(o *Options) {
		o.Allowed = func(_ context.Context, _ *core.User, title *core.Title) bool { return title.Key != blocked }
		o.FilterAvailable = func(_ context.Context, titles []core.Title) []core.Title {
			return slices.DeleteFunc(slices.Clone(titles), func(title core.Title) bool { return title.Key == heldWestern })
		}
	})
	h.cat.set(core.Title{Key: core.MovieKey(70082), Type: core.TypeMovie, Genres: []string{"Western"}, Language: "en",
		ContentRating: "R", Rating: 8, VoteCount: 9000, Popularity: 9, Released: testNow.AddDate(-1, 0, 0)})
	h.finish(7, watched, testNow.AddDate(0, -1, 0))
	user := core.User{ID: 7, MaxContentRating: "PG"}
	model := h.rebuild(user)
	kinds := []string{KindPopular, KindTopRated, KindNewReleases}
	scopes := []struct {
		name  string
		page  core.PageKey
		scope core.RowScope
		small bool
	}{
		{name: "whole Home", page: core.PageHome},
		{name: "a row per library", page: core.PageHome, scope: core.RowScope{PerLibrary: true, Libraries: []core.LibraryID{smallLibrary}}, small: true},
		{name: "chosen libraries", page: core.PageHome, scope: core.RowScope{Libraries: []core.LibraryID{smallLibrary}}, small: true},
		{name: "library page", page: libPage(1)},
		{name: "small library's page", page: libPage(smallLibrary), small: true},
	}
	for _, genre := range []string{"Western", GenreAnime} {
		for _, kind := range kinds {
			for _, tc := range scopes {
				t.Run(genre+"/"+kind+"/"+tc.name, func(t *testing.T) {
					row := genreRowOf(kind, genre)
					row.Scope = tc.scope
					pl := h.e.compilePlan(t.Context(), rpage(tc.page, row), true, user.ID)
					section := core.TypeMovie
					if tc.page == core.PageHome {
						section = ""
					}
					rows := h.e.pageRows(t.Context(), pl, model, nil, &user, section)
					titles := 0
					for _, row := range rows {
						titles += len(row.items)
					}
					if len(rows) != 1 || titles < 20 {
						t.Fatalf("%d titles in %d rows", titles, len(rows))
					}
					seen := map[core.RatingKey]bool{}
					for _, item := range rows[0].items {
						title := item.t
						switch {
						case seen[title.Key], !genreMatches(&title, genre), title.ContentRating != "PG",
							title.Key == blocked, title.Key == watched, title.Key == heldWestern, tc.small && title.Key%2 != 0,
							kind == KindNewReleases && testNow.Sub(title.Released) > recentDays*24*time.Hour:
							t.Errorf("wrong title %s %s %s", title.Key, title.Title, title.ContentRating)
						}
						seen[title.Key] = true
					}
				})
			}
		}
	}
}

func TestPreviewShowsTheServedRowWithAGenre(t *testing.T) {
	h := genreHarness(t, nil)
	user := core.User{ID: 7}
	h.rebuild(user)
	row := genreRowOf(KindPopular, "Western")
	page := rpage(core.PageHome, row)
	page.ListOrder = true
	hc := hubContext(testNow, core.DeviceTV)
	preview, err := previewDraft(h.e, t.Context(), &user, hc, "", 12, page)
	if err != nil {
		t.Fatal(err)
	}
	mustSavePage(t, h.e, page)
	keys := func(rows []core.HomeRow) (out []core.RatingKey) {
		if served := rowByKind(rows, KindPopular); served != nil {
			for _, title := range served.Items {
				out = append(out, title.Key)
			}
		}
		return out
	}
	want, got := keys(preview.Rows), keys(h.e.home(t.Context(), &user, hc, "", 12, true).Rows)
	if len(got) != 12 || !slices.Equal(got, want) {
		t.Fatalf("served %d titles %v, preview %v", len(got), got, want)
	}
}

// The first viewer of a genre reads it for everyone under the same rules.
func TestRowsWithAGenreShareTheirReads(t *testing.T) {
	h := genreHarness(t, nil)
	var rows []core.Row
	for _, kind := range []string{KindPopular, KindTopRated, KindNewReleases} {
		rows = append(rows, genreRowOf(kind, "Western"))
	}
	pl := h.e.compilePlan(t.Context(), rpage(core.PageHome, rows...), true, 7)
	model := h.rebuild(core.User{ID: 7})
	reads := func(user core.User) int {
		before := h.cat.callCount("browse")
		if got := h.e.pageRows(reqmemo.With(t.Context()), pl, model, nil, &user, ""); len(got) != 3 {
			t.Fatalf("%d rows", len(got))
		}
		return h.cat.callCount("browse") - before
	}
	if n := reads(core.User{ID: 7}); n == 0 || n > 10 {
		t.Errorf("first viewer: %d reads", n)
	}
	if n := reads(core.User{ID: 8}); n != 0 {
		t.Errorf("second viewer: %d reads", n)
	}
}
