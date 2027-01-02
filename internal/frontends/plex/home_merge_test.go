package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/personalize"
)

func TestMergeLibraryPiecesInterleavesCombinedRow(t *testing.T) {
	items := func(keys ...string) []model.Metadata {
		out := make([]model.Metadata, len(keys))
		for i, k := range keys {
			out[i] = model.Metadata{RatingKey: k}
		}
		return out
	}
	rows := []model.Hub{
		{HubIdentifier: "movie.trending@1", Type: "movie", Title: "Trending", HubKey: "/library/metadata/m1,m2,m3?etherHub=movie.trending%401&contentDirectoryID=1", Key: "/hubs/items/movie.trending%401?contentDirectoryID=1", More: true, ShelfGeneration: "of-movies", MembershipSize: model.Ptr(3), Metadata: items("m1", "m2", "m3")},
		{HubIdentifier: "home.continue", Type: "mixed", Metadata: items("c1")},
		{HubIdentifier: "tv.trending@2", Type: "show", Title: "Trending", ShelfGeneration: "of-shows", MembershipSize: model.Ptr(3), Metadata: items("s1", "m2", "s2")},
		{HubIdentifier: "x.r1234abcd@1", Library: 1, Type: "movie", Metadata: items("p1")},
		{HubIdentifier: "x.r1234abcd@2", Library: 2, Type: "show", Metadata: items("p2")},
		{HubIdentifier: "collections@1", Type: "collection", Directory: []model.Directory{{Key: "col1"}}},
		{HubIdentifier: "collections@2", Type: "collection", Directory: []model.Directory{{Key: "col2"}}},
	}
	layoutIDs := map[string]string{
		"movie.trending@1": "movie.trending", "tv.trending@2": "tv.trending",
		"x.r1234abcd@1": "x.r1234abcd", "x.r1234abcd@2": "x.r1234abcd",
		"collections@1": "collections", "collections@2": "collections",
	}
	got := mergeLibraryPieces(rows, layoutIDs)
	var ids []string
	for _, h := range got {
		ids = append(ids, h.HubIdentifier)
	}
	if want := []string{"movie.trending@1", "home.continue", "x.r1234abcd@1", "x.r1234abcd@2", "collections@1", "collections@2"}; !slices.Equal(ids, want) {
		t.Fatalf("rows = %v, want %v", ids, want)
	}
	merged := got[0]
	var keys []string
	for _, m := range merged.Metadata {
		keys = append(keys, m.RatingKey)
	}
	if want := []string{"m1", "s1", "m2", "m3", "s2"}; !slices.Equal(keys, want) {
		t.Fatalf("merged items = %v, want %v", keys, want)
	}
	if merged.Type != "mixed" || merged.Size != 5 || merged.More || merged.TotalSize == nil || *merged.TotalSize != 5 {
		t.Fatalf("merged shape: type %q size %d more %v total %v", merged.Type, merged.Size, merged.More, merged.TotalSize)
	}
	if merged.HubKey != "/library/metadata/m1,s1,m2,m3,s2" || merged.Key != merged.HubKey+"?etherPage=1" {
		t.Fatalf("merged keys: hubKey %q key %q", merged.HubKey, merged.Key)
	}
	// Cut for the screen it still names all of its titles, and no piece's list.
	cut := capHubCards(merged, 2)
	if cut.Key != merged.Key || cut.HubKey != "/library/metadata/m1,s1" || !cut.More || cut.TotalSize == nil || *cut.TotalSize != 5 {
		t.Fatalf("cut row: hubKey %q key %q more %v total %v", cut.HubKey, cut.Key, cut.More, cut.TotalSize)
	}
	if rows[0].Size != 0 || len(rows[0].Metadata) != 3 {
		t.Fatal("merge changed the input row")
	}
}

// combinedHome gives f this Home for a library of movies and one of shows.
func combinedHome(t *testing.T, f *fixture, catalog core.Catalog, home core.RowPage) {
	t.Helper()
	ctx := t.Context()
	engine, err := personalize.New(personalize.Options{
		DB: discoveryDB(t), Catalog: catalog, State: f.srv.state(),
		RefreshEvery: -1, FlushEvery: time.Hour, MinRowItems: -1, Now: func() time.Time { return fixedNow },
		PageLibraries: func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Caps: []string{core.CapCatalogue, core.CapCharts}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Caps: []string{core.CapCatalogue, core.CapCharts}},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	f.srv.setRecommender(engine)
	if err := engine.Rebuild(ctx, &ownerUser); err != nil {
		t.Fatal(err)
	}
	home.Key = core.PageHome
	if _, err := engine.SavePage(ctx, home); err != nil {
		t.Fatal(err)
	}
}

// longTrending is a catalogue with twenty movies and twenty shows in Trending. The third
// of each is one that a child may not see.
type longTrending struct {
	recommendationsCatalog
	movies, shows []core.Title
}

func newLongTrending(f *fixture) longTrending {
	c := longTrending{recommendationsCatalog: recommendationsCatalog{f.catalog}}
	for n := range int64(20) {
		movie := core.Title{Key: core.MovieKey(9000 + n), Type: core.TypeMovie, Title: fmt.Sprint("Movie ", n), ContentRating: "G", Year: 2001, Released: fixedNow.AddDate(-20, 0, 0)}
		show := core.Title{Key: core.ShowKey(9000 + n), Type: core.TypeShow, Title: fmt.Sprint("Show ", n), ContentRating: "TV-G", Year: 2001, Released: fixedNow.AddDate(-20, 0, 0)}
		if n == 2 {
			movie.ContentRating, show.ContentRating = "R", "TV-MA"
		}
		c.movies, c.shows = append(c.movies, movie), append(c.shows, show)
		f.catalog.titles[movie.Key], f.catalog.titles[show.Key] = movie, show
	}
	return c
}

func (c longTrending) List(_ context.Context, name string, typ core.MediaType, _ int) ([]core.Title, error) {
	if name != "trending_day" {
		return nil, nil
	}
	if typ == core.TypeShow {
		return c.shows, nil
	}
	return c.movies, nil
}

// A combined row that is longer than what Home shows of it goes on with the titles of both
// libraries, for each viewer with those they may see. Where Home has places for suggestions,
// as it has until somebody takes them away, these are all titles of the row.
func TestCombinedRowGoesOnWithBothLibraries(t *testing.T) {
	kid := core.User{ID: 3, PlexID: 3003, Username: "kid", MaxContentRating: "PG"}
	for _, tc := range []struct{ suggestions, ranked bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		for _, viewer := range []core.User{ownerUser, kid} {
			t.Run(fmt.Sprintf("suggestions=%t/ranked=%t/%s", tc.suggestions, tc.ranked, viewer.Username), func(t *testing.T) {
				f := newFixture(func(d *testServerDeps) { d.DisableEnrichment = true })
				defer f.srv.Close()
				f.srv.testAuth().users["viewer"] = viewer
				catalog := newLongTrending(f)
				page := core.RowPage{Rows: []core.Row{{
					Name: "Trending Today", Look: core.RowLook{Numbered: &tc.ranked},
					Source:    core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}},
					Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1},
				}}}
				if tc.suggestions {
					page.ListOrder = true
					page.Rows = append(page.Rows, core.Row{Source: core.RowSource{Kind: personalize.KindPickedByEther}, Placement: core.RowPlacement{Mode: core.PlacementAuto}})
				}
				combinedHome(t, f, catalog, page)
				ask := func(path string) model.MediaContainer {
					t.Helper()
					w := f.get(t, path, "Accept", "application/json", "X-Plex-Token", "viewer", "X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome")
					if w.Code != http.StatusOK {
						t.Errorf("%s: %d", path, w.Code)
						return model.MediaContainer{}
					}
					return decodeShelfContainer(t, w.Body.Bytes())
				}
				keys := func(items []model.Metadata) (out []string) {
					for _, item := range items {
						out = append(out, item.RatingKey)
					}
					return out
				}
				home := ask("/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12").Hub
				if len(home) != 1 {
					t.Fatalf("%d rows: %+v", len(home), home)
				}
				row, cards := home[0], 12
				if tc.ranked {
					cards = 10
				}
				var want []string
				for n := range catalog.movies {
					if viewer.MaxContentRating != "" && n == 2 {
						continue
					}
					want = append(want, catalog.movies[n].Key.String(), catalog.shows[n].Key.String())
				}
				if !tc.suggestions {
					want = want[:2*12] // each library gives as many as were asked for
				}
				if got := keys(row.Metadata); !row.More || !slices.Equal(got, want[:cards]) {
					t.Fatalf("Home shows %v, more %t, want %v", got, row.More, want[:cards])
				}
				if strings.Contains(row.Key+row.HubKey, shelfGenerationParam) {
					t.Errorf("the row has the name of one library's list: %s, %s", row.Key, row.HubKey)
				}
				if got := keys(ask(row.HubKey).Metadata); !slices.Equal(got, want[:cards]) {
					t.Errorf("its cards are read again as %v, want %v", got, want[:cards])
				}
				for start := cards; start < len(want); start += 5 {
					next := ask(fmt.Sprintf("%s&X-Plex-Container-Start=%d&X-Plex-Container-Size=5", row.Key, start))
					total := -1
					if next.TotalSize != nil {
						total = *next.TotalSize
					}
					if got, page := keys(next.Metadata), want[start:min(start+5, len(want))]; !slices.Equal(got, page) || total != len(want) {
						t.Errorf("the page from %d is %v of %d, want %v of %d", start, got, total, page, len(want))
					}
				}
				for _, all := range []string{row.Key, row.Key + "&X-Plex-Container-Start=0&X-Plex-Container-Size=50"} {
					if got := keys(ask(all).Metadata); !slices.Equal(got, want) {
						t.Errorf("Show all is %v, want %v", got, want)
					}
				}

				// The address in a child's hands brings nothing that is not for them.
				f.srv.testAuth().users["viewer"] = kid
				want = slices.DeleteFunc(want, func(key string) bool {
					return key == catalog.movies[2].Key.String() || key == catalog.shows[2].Key.String()
				})
				if got := keys(ask(row.Key).Metadata); !slices.Equal(got, want) {
					t.Errorf("a child gets %v by the address of %s's row, want %v", got, viewer.Username, want)
				}
			})
		}
	}
}

func TestCombinedHomeMergesMixedRow(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	trending := core.Row{
		Name:      "Trending Today",
		Source:    core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1},
	}
	perLib := core.Row{
		Source:    core.RowSource{Kind: personalize.KindTrending, Params: map[string]string{"window": "day"}},
		Scope:     core.RowScope{PerLibrary: true},
		Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2},
	}
	combinedHome(t, f, recommendationsCatalog{f.catalog}, core.RowPage{Rows: []core.Row{trending, perLib}})

	readHubs := func(path string, client ...string) []model.Hub {
		t.Helper()
		headers := append([]string{"Accept", "application/json"}, client...)
		rec := f.get(t, path, headers...)
		var body struct{ MediaContainer model.MediaContainer }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != 200 || err != nil {
			t.Fatalf("%s: status %d, decode %v: %s", path, rec.Code, err, rec.Body.String())
		}
		return body.MediaContainer.Hub
	}

	for _, tc := range []struct {
		name    string
		first   string
		second  string
		headers []string
		want    []string
	}{
		{
			name:    "Apple TV per-pin",
			first:   "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			second:  "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS"},
		},
		{
			name:    "Android TV per-pin",
			first:   "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			second:  "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android"},
		},
		{
			name:    "Plex Web multi-directory",
			first:   "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web", "X-Plex-Platform", "Chrome"},
		},
		{
			name:    "Plex Web no pins",
			first:   "/hubs/promoted?contentDirectoryID=&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web"},
			want:    []string{"Trending Today"},
		},
		{
			name:    "Plex Web named directory with no pins",
			first:   "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex Web"},
			want:    []string{"Trending Today"},
		},
		{
			name:    "Android TV one pin",
			first:   "/hubs/promoted?contentDirectoryID=2&pinnedContentDirectoryID=2&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android"},
			want:    []string{"Trending Today", "Trending TV Shows"},
		},
		{
			name:    "iOS no pins",
			first:   "/hubs?contentDirectoryID=&pinnedContentDirectoryID=&excludeContinueWatching=1&count=12",
			headers: []string{"X-Plex-Product", "Plex for iOS", "X-Plex-Platform", "iOS"},
			want:    []string{"Trending Today"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubs := readHubs(tc.first, tc.headers...)
			var titles []string
			for _, h := range hubs {
				titles = append(titles, h.Title)
			}
			wantTitles := []string{"Trending Today", "Trending Movies", "Trending TV Shows"}
			if tc.want != nil {
				wantTitles = tc.want
			}
			if !slices.Equal(titles, wantTitles) {
				t.Fatalf("titles = %q, want %q", titles, wantTitles)
			}
			merged := hubs[0]
			if merged.Type != "mixed" {
				t.Fatalf("merged hub %q type = %q, want mixed", merged.Title, merged.Type)
			}
			wantKeys := []string{fightClub.Key.String(), breakingBad.Key.String()}
			var keys []string
			for _, m := range merged.Metadata {
				keys = append(keys, m.RatingKey)
			}
			if !slices.Equal(keys, wantKeys) {
				t.Fatalf("merged keys = %v, want %v", keys, wantKeys)
			}
			// Paged expansion of the merged row must return both libraries' titles.
			expand := f.get(t, merged.Key, append([]string{"Accept", "application/json", "X-Plex-Container-Start", "0", "X-Plex-Container-Size", "12"}, tc.headers...)...)
			var detail struct {
				MediaContainer struct {
					Metadata []struct {
						RatingKey string `json:"ratingKey"`
					} `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			if err := json.Unmarshal(expand.Body.Bytes(), &detail); expand.Code != 200 || err != nil {
				t.Fatalf("expand %s: status %d err %v", merged.Key, expand.Code, err)
			}
			var expandedKeys []string
			for _, m := range detail.MediaContainer.Metadata {
				expandedKeys = append(expandedKeys, m.RatingKey)
			}
			if !slices.Equal(expandedKeys, wantKeys) {
				t.Fatalf("expanded keys = %v, want %v", expandedKeys, wantKeys)
			}
			if tc.second != "" {
				if rest := readHubs(tc.second, tc.headers...); len(rest) != 0 {
					t.Fatalf("secondary pin returned %d rows, want 0", len(rest))
				}
			}
		})
	}
}
