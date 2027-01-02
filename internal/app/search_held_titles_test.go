package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// A new film waits for a release that plays, unless the owner's Radarr has it.
// A search over everything finds what the owner has. Plex's own hubs ask for
// the release once more, and show it in the library only.
func TestSearchFindsNewTitlesTheOwnerHas(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppIn(t, t.TempDir(), true, Options{}, nil)
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}}}
		c.Availability.MovieMode, c.Availability.ShowMode = config.ModeDigital, config.ModePlayable
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fresh, old := time.Now().Add(-9*24*time.Hour), time.Now().Add(-9*365*24*time.Hour)
	film := func(id int64, title string, released time.Time) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: title, Released: released, Year: released.Year()}
	}
	series := func(id int64, title string, released time.Time) []core.Title {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: title, Released: released, Year: released.Year()}
		return []core.Title{show,
			{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Title: title + " Pilot", Released: released}}
	}
	titles := slices.Concat(
		[]core.Title{film(1, "Lantern Alpha", fresh), film(2, "Lantern Bravo", fresh), film(3, "Lantern Charlie", old)},
		series(4, "Lantern Delta", fresh), series(5, "Lantern Echo", fresh), series(6, "Lantern Foxtrot", old))
	for _, title := range titles {
		if err := a.catalog.UpsertTitle(ctx, title, title.Type != core.TypeEpisode); err != nil {
			t.Fatal(err)
		}
	}
	for _, lib := range []struct {
		source, base string
		typ          core.MediaType
		has          []core.RatingKey
	}{
		{"arr:radarr", "movie", core.TypeMovie, []core.RatingKey{core.MovieKey(1)}},
		{"arr:sonarr", "show", core.TypeShow, []core.RatingKey{core.ShowKey(4), core.EpisodeKey(4, 1, 1)}},
	} {
		view := map[string][2]string{"movie": {"movies", "movies"}, "show": {"tvshows", "shows"}}[lib.base]
		if _, err := a.libraries.Create(ctx, lib.source, lib.typ, nil, "show", core.Presentations{Plex: &core.PlexPresentation{Base: lib.base},
			MediaBrowser: &core.MediaBrowserPresentation{CollectionType: view[0]}, Vela: &core.VelaPresentation{Type: view[1]}}, libraries.WithCatalogueSources([]string{lib.source})); err != nil {
			t.Fatal(err)
		}
		for i, key := range lib.has {
			if key.Kind() == core.KindEpisode {
				continue // an episode belongs to its series' library
			}
			for _, insert := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES(?,?,?,'','{"hasFile":true,"statistics":{"episodeFileCount":1}}')`, []any{lib.source, i + 1, key}},
				{`INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, []any{lib.source, key}},
			} {
				if _, err := a.db.ExecContext(ctx, insert.query, insert.args...); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := a.catalog.RefreshLibraryMembership(ctx, lib.source); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{}
	for _, app := range []string{"vela", "jellyfin"} {
		device := core.Device{ID: "d-" + app}
		if tokens[app], err = grants.Issue(ctx, owner.ID, nil, app, device); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = grants.IssueRefresh(ctx, "vela", tokens["vela"], core.Device{ID: "d-vela"}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	a.frontends.start(ctx, server.Listener.Addr())
	for _, app := range []struct {
		name, method, path, body string
		head                     map[string]string
		films                    []string
	}{
		{"plex", http.MethodGet, "/hubs/search?query=lantern&limit=20", "", map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "p"}, []string{"Lantern Charlie"}},
		{"vela", http.MethodPost, "/vela/v0/search", `{"idempotencyKey":"k","query":"lantern","mode":"fast","limit":20}`, map[string]string{"Authorization": "Bearer " + tokens["vela"], "X-Vela-Device-Id": "d-vela"}, []string{"Lantern Alpha", "Lantern Charlie"}},
		{"jellyfin", http.MethodGet, "/jellyfin/Items?searchTerm=lantern&recursive=true&includeItemTypes=Movie,Series,Episode&limit=20", "", map[string]string{"X-Emby-Token": tokens["jellyfin"]}, []string{"Lantern Alpha", "Lantern Charlie"}},
	} {
		r := httptest.NewRequest(app.method, app.path, strings.NewReader(app.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		for k, v := range app.head {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		var got []string
		for _, title := range titles {
			if strings.Contains(w.Body.String(), `"`+title.Title+`"`) {
				got = append(got, title.Title)
			}
		}
		want := app.films
		for _, name := range []string{"Delta", "Echo", "Foxtrot"} {
			want = append(want, "Lantern "+name, "Lantern "+name+" Pilot")
		}
		if w.Code != http.StatusOK || !slices.Equal(got, want) {
			t.Errorf("%s: %d, finds %q, want %q", app.name, w.Code, got, want)
		}
	}
}
