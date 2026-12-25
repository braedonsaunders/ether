package plex

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/personalize"
)

// A plugin library that an app has not pinned keeps what is half watched there off
// Home, for everybody. Films and series are on it, pinned or not.
func TestUnpinnedPluginLibraryStaysOffHome(t *testing.T) {
	// More of them than a row holds, all newer than the film.
	clips := map[core.RatingKey]core.Title{}
	for i := range int64(30) {
		key := core.PluginKey(i + 1)
		clips[key] = core.Title{Key: key, Type: core.TypeMovie, LibraryID: 7, Title: "Clip", ContentRating: "PG"}
		if i%2 == 1 {
			clips[key] = core.Title{Key: key, Type: core.TypeEpisode, LibraryID: 7, Title: "Clip", Season: 1, Episode: int(i), ContentRating: "PG"}
		}
	}
	exp := &continuePluginExperience{&pluginParentBatchExperience{pluginBrowseExperience: &pluginBrowseExperience{items: clips}}}
	var engine *personalize.Engine
	f := newFixture(func(d *testServerDeps) {
		var err error
		engine, err = personalize.New(personalize.Options{
			DB: discoveryDB(t), Catalog: recommendationsCatalog{d.Catalog.(*fakeCatalog)}, State: d.State,
			RefreshEvery: -1, FlushEvery: time.Hour, MinRowItems: -1, Now: func() time.Time { return fixedNow },
		})
		if err != nil {
			t.Fatal(err)
		}
		d.Recommender = engine
		exp.Experience = d.experienceService()
		d.Host.Experience = exp
	})
	t.Cleanup(engine.Close)
	defer f.srv.Close()
	if _, err := engine.SavePage(context.Background(), core.RowPage{Key: core.PageHome, Rows: []core.Row{
		{Source: core.RowSource{Kind: personalize.KindContinue}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
	}}); err != nil {
		t.Fatal(err)
	}
	viewers := map[string]core.User{
		"":        ownerUser,
		"viewer":  {ID: 88},
		"limited": {ID: 89, AllowedLibraries: []core.LibraryID{1, 7}, MaxContentRating: "R"},
	}
	for token, viewer := range viewers {
		if token != "" {
			f.srv.testAuth().users[token] = viewer
		}
		film := ws(fightClub.Key, 600000, 0)
		film.LastViewedAt = fixedNow.Add(-48 * time.Hour)
		f.state.set(viewer.ID, film)
		for key := range clips {
			f.state.set(viewer.ID, ws(key, 600000, 0))
		}
	}
	routes := []string{"/hubs", "/hubs/promoted", "/hubs/continueWatching", "/hubs/continueWatching/items", "/hubs/home/continueWatching",
		"/hubs/items/home.continue", "/hubs/items/home.ether.started", "/hubs/items/continueWatching", "/hubs/items/home.ondeck", "/hubs/home/onDeck"}
	for token := range viewers {
		for _, product := range []string{"Plex Web", "Plex for iOS", "Plex for Android (Mobile)", "Plex for Apple TV", "Plex for Android (TV)",
			"Plex for Roku", "Plex for Samsung", "Plex for LG"} {
			for _, route := range routes {
				if route == "/hubs/promoted" && product == "Plex for Android (TV)" {
					continue // asks for the row by itself
				}
				// In turn, so that a kept row would show.
				for _, tt := range []struct {
					query string
					clips bool
				}{
					{"contentDirectoryID=1,2,7&pinnedContentDirectoryID=1,2,7", true},
					{"contentDirectoryID=1,2&pinnedContentDirectoryID=1,2", false},
					{"contentDirectoryID=1,2,7", true},
					{"contentDirectoryID=1,2", false},
					{"contentDirectoryID=1&pinnedContentDirectoryID=1,2", false},
					{"", true},
					{"pinnedContentDirectoryID=1,2", false},
				} {
					headers := []string{"X-Plex-Product", product}
					if token != "" {
						headers = append(headers, "X-Plex-Token", token)
					}
					rec := f.get(t, route+"?"+tt.query, headers...)
					body := rec.Body.String()
					film, shown := strings.Contains(body, `ratingKey="`+fightClub.Key.String()+`"`), strings.Contains(body, `title="Clip"`)
					episodes := strings.HasSuffix(strings.ToLower(route), "ondeck")
					if token == "limited" && route == "/hubs/items/home.ondeck" {
						shown = shown && !tt.clips // a rating limit hides an episode without its series there
						tt.clips = false
					}
					if shown != tt.clips || !tt.clips && !film && !episodes {
						t.Errorf("%q %s %s?%s: %d, plugin titles %t, want %t, the film %t", token, product, route, tt.query, rec.Code, shown, tt.clips, film)
					}
				}
			}
		}
	}
}
