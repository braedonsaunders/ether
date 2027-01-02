package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestBrowseFindsTitlesByProviderID(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.SetAnimeTitleIDs(func(db string, id int64) (core.IDs, core.MediaType, bool) {
		return core.IDs{TVDB: 79126}, core.TypeShow, db == "anilist" && id == 5
	})
	ctx := t.Context()
	released := time.Date(2002, 6, 2, 0, 0, 0, 0, time.UTC)
	show := core.Title{
		Key: core.ShowKey(1438), Type: core.TypeShow, Title: "The Wire", Released: released,
		IDs:  core.IDs{TMDB: 1438, IMDB: "tt0306414", TVDB: 79126},
		Cast: []core.Person{{TMDB: 17647, IMDB: "nm0922035", Name: "Actor"}},
	}
	// The same number is a different title in the movie namespace.
	movie := core.Title{
		Key: core.MovieKey(1438), Type: core.TypeMovie, Title: "Another title", Released: released,
		IDs: core.IDs{TMDB: 1438, IMDB: "tt0000001"},
	}
	for _, title := range []core.Title{show, movie} {
		if err := c.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		typ   core.MediaType
		want  core.RatingKey
	}{
		{"tt0306414", core.TypeShow, show.Key},
		{"tmdb:1438", core.TypeShow, show.Key},
		{"tmdb:1438", core.TypeMovie, movie.Key},
		{"tmdb:movie:1438", core.TypeShow, 0},
		{"https://www.themoviedb.org/tv/1438-the-wire", core.TypeShow, show.Key},
		{"tvdb:79126", core.TypeShow, show.Key},
		{"tvdb:79126", core.TypeMovie, 0},
		{"tvdb:1", core.TypeShow, 0},
		{"anilist:5", core.TypeShow, show.Key},
		{"anilist:6", core.TypeShow, 0},
		{"nm0922035", core.TypeShow, show.Key},
		{"tmdb:person:17647", core.TypeShow, show.Key},
		{"the wire", core.TypeShow, show.Key},
	} {
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: tc.typ, Query: tc.query}, Limit: 10})
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		if tc.want == 0 && len(page.Items) != 0 || tc.want != 0 && (len(page.Items) != 1 || page.Items[0].Key != tc.want) {
			t.Errorf("%s in %s = %v, want %d", tc.query, tc.typ, page.Items, tc.want)
		}
	}
}
