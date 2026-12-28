package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// Plex's lists of genres, studios, countries and ratings have the values of the films a
// viewer may see, as Jellyfin's do. The owner's lists have all.
func TestPlexFilterListsFollowTheViewersRules(t *testing.T) {
	ctx := t.Context()
	if dsn, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, dsn)
	}
	a := setupTestAppConfigured(t, true, Options{fixtureDisableAvailability: true}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}, "vela": {Enabled: true}}
	})
	for i, film := range []struct{ genre, studio, country, rating, label string }{
		{"Drama", "Open", "US", "PG", "Family"}, {"Comedy", "Open", "CA", "G", "Family"}, {"War", "Late", "DE", "R", "Family"},
		{"Horror", "Dark", "FR", "PG", "Family"}, {"Music", "Quiet", "IT", "PG", "Family"}, {"Western", "Far", "ES", "PG", ""},
	} {
		title := core.Title{Key: core.MovieKey(int64(9100 + i)), Type: core.TypeMovie, Title: film.genre, Released: time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC), Runtime: 90 * time.Minute,
			Genres: []string{film.genre}, Studios: []string{film.studio}, Countries: []string{film.country}, ContentRating: film.rating}
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
		if film.label != "" {
			if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)`, title.Key, strings.ToLower(film.label)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,max_content_rating,created_at,updated_at)
		VALUES(1,101,'owner',1,1,'',0,0),(2,102,'child',0,1,'PG-13',0,0),(3,103,'none',0,1,'',0,0)`); err != nil {
		t.Fatal(err)
	}
	for id, label := range map[int]string{2: "Family", 3: "Nothing"} {
		if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_plex_defaults(user_id,plex_id,payload,updated_at) VALUES(?,?,?,0)`, id, 100+id, `{"filterMovies":"label=`+label+`","filterTelevision":"","hasSettings":true}`); err != nil {
			t.Fatal(err)
		}
	}
	viewers, err := perfharness.MintCredentials(ctx, a.db, 3)
	if err == nil {
		err = a.users.RefreshViewers(ctx)
	}
	if err == nil {
		err = a.safety.Put(ctx, 2, safety.Policy{BlockedGenres: []string{"horror"}})
	}
	if err == nil {
		err = a.catalog.PutViewerRules(ctx, 2, catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{{
			Action: "hide", MediaType: "movie", Match: "all", Rules: []core.CollectionRule{{Field: "studio", Op: "in", Value: json.RawMessage(`["Quiet"]`)}}}}})
	}
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)
	jellyfin, err := a.newSurfaceExperience("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][][]string{ // owner, child, none
		"genre":         {{"Comedy", "Drama", "Horror", "Music", "War", "Western"}, {"Comedy", "Drama"}, nil},
		"studio":        {{"Dark", "Far", "Late", "Open", "Quiet"}, {"Open"}, nil},
		"contentRating": {{"G", "PG", "R"}, {"G", "PG"}, nil},
		"country":       {nil, nil, nil}, // named by the app; compared by number
	}
	countries := []int{6, 2, 0}
	for i, viewer := range viewers {
		call := signInToApps(t, server.URL, viewer)
		user, err := a.users.PolicyUser(ctx, viewer.ID)
		if err != nil {
			t.Fatal(err)
		}
		for facet, lists := range want {
			for _, typ := range []string{"", "?type=1"} {
				code, body := call("plex", "GET", "/library/sections/1/"+facet+typ, "")
				var doc struct {
					MediaContainer struct {
						Directory []struct{ Key, Title string }
					}
				}
				if err := json.Unmarshal([]byte(body), &doc); code != 200 || err != nil {
					t.Fatalf("%s %s: %d %v %.200s", viewer.Username, facet, code, err, body)
				}
				var got, same []string
				for _, d := range doc.MediaContainer.Directory {
					got = append(got, d.Title)
				}
				slices.Sort(got)
				if facet == "country" {
					if len(got) != countries[i] {
						t.Errorf("%s: countries %v, want %d", viewer.Username, got, countries[i])
					}
				} else if !slices.Equal(got, lists[i]) {
					t.Errorf("%s: %s %v, want %v", viewer.Username, facet, got, lists[i])
				}
				values, err := jellyfin.(interface {
					FilterFacets(_ context.Context, _ *core.Viewer, _ core.Device, _, _ string) ([]core.FacetValue, error)
				}).FilterFacets(ctx, user, core.Device{}, "1", facet)
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range values {
					same = append(same, v.Title)
				}
				slices.Sort(same)
				if !slices.Equal(got, same) {
					t.Errorf("%s: %s %v in Plex, %v in Jellyfin", viewer.Username, facet, got, same)
				}
			}
		}
	}
}
