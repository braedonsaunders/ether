package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/stremio"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/plextv"
)

type begunIdentity struct{ frontendtest.Identity }

func (begunIdentity) GrantScope(context.Context, string, core.Device) (string, error) {
	return "begun", nil
}
func (i begunIdentity) GrantScopeCurrent(ctx context.Context, _ string, _ core.Device) (*core.User, error) {
	return i.ResolveFunc(ctx, "")
}

func episodeApps(t *testing.T, a *App, viewer *core.User) map[string]http.Handler {
	t.Helper()
	ctx := t.Context()
	signedIn := begunIdentity{frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
		ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
			return viewer, time.Time{}, nil
		},
	}}
	apps := map[string]http.Handler{"plex": a.Handler()}
	for app, f := range map[core.Protocol]frontend.Frontend{
		"jellyfin": mediabrowser.Jellyfin{MachineID: "begun"}, "emby": mediabrowser.Emby{MachineID: "begun"},
		"stremio": stremio.Frontend{},
		"silo":    silo.Frontend{MachineID: "begun"}, "vela": vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)},
	} {
		exp, err := a.newSurfaceExperience(app)
		if err != nil {
			t.Fatal(err)
		}
		inst, err := f.Mount(ctx, frontend.Host{Identity: signedIn, Sessions: frontendtest.Sessions{}, Experience: exp})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		apps[string(app)] = inst.Handler()
	}
	return apps
}

// mountApps serves every app to viewer. What it returns asks one of them.
func mountApps(t *testing.T, a *App, viewer *core.User) func(app, method, path, body string) (int, string) {
	t.Helper()
	ctx := t.Context()
	apps := episodeApps(t, a, viewer)
	return func(app, method, path, body string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		for k, v := range map[string]string{"Accept": "application/json", "Content-Type": "application/json", "Idempotency-Key": fmt.Sprint(time.Now().UnixNano()), "X-Plex-Token": "test-owner",
			"Authorization": "Bearer fixture", "X-Emby-Token": "fixture", "X-Emby-Device-Id": "begun", "X-Vela-Device-Id": "begun", "X-Silo-Device-Id": "begun", "X-Plex-Client-Identifier": "begun"} {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		apps[app].ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
}

// idNamed is the ID of the first item of that name in an answer.
func idNamed(t *testing.T, body, name string) string {
	t.Helper()
	var v any
	_ = json.Unmarshal([]byte(body), &v)
	found := ""
	var walk func(any)
	walk = func(x any) {
		switch y := x.(type) {
		case []any:
			for _, z := range y {
				walk(z)
			}
		case map[string]any:
			if y["title"] == name || y["Name"] == name || y["name"] == name {
				for _, field := range []string{"Id", "id"} {
					if s, ok := y[field].(string); ok && found == "" {
						found = s
					}
				}
			}
			for _, z := range y {
				walk(z)
			}
		}
	}
	walk(v)
	if found == "" {
		t.Fatalf("%s is not in %.300s", name, body)
	}
	return found
}

// An episode that waits for a copy stays in its place for whoever has begun it, and
// every page they open still opens: a check that knows less than the list refuses the
// whole page.
func TestABegunWaitingEpisodeKeepsItsPlaceInEveryApp(t *testing.T) {
	t.Run("begun before the first page", func(t *testing.T) { testBegunWaitingEpisode(t, false) })
	t.Run("begun after it", func(t *testing.T) { testBegunWaitingEpisode(t, true) })
}

func testBegunWaitingEpisode(t *testing.T, later bool) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Host: "127.0.0.1", Port: 1}}
		c.Indexers = []config.Indexer{{ID: "feed", Name: "Feed", URL: "http://127.0.0.1:1", APIKey: "x", Enabled: true}}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const id = 90210
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Copper Harbour", Year: 2025, Language: "en", IDs: core.IDs{TMDB: id}, Released: day.AddDate(-1, 0, 0), LeafCount: 3,
		Cast: []core.Person{{TMDB: 77, Name: "Ada Quill", Role: "Mate"}}}
	season := core.Title{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ShowKey: show.Key, ShowTitle: show.Title, Season: 1, Title: "Season 1", Released: day.AddDate(0, 0, -40)}
	put := func(title core.Title) {
		t.Helper()
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	put(show)
	put(season)
	copyOf := func(n int) {
		t.Helper()
		got, err := a.catalog.CachedTitle(ctx, core.EpisodeKey(id, 1, n))
		if err != nil {
			t.Fatal(err)
		}
		a.availability.Observe(ctx, got, core.Release{ID: fmt.Sprint("copy", n), Name: fmt.Sprintf("Copper.Harbour.S01E%02d.1080p.WEB-DL.H.264-QUAY", n), Indexer: "Feed",
			NZBURL: "https://example.invalid/x", Size: 2 << 30, Protocol: core.ProtocolUsenet, PubDate: now.Add(-2 * time.Hour)})
	}
	for n, name := range []string{"Reel Old", "Reel Ready", "Reel Waiting"} {
		released := day
		if n == 0 {
			released = day.AddDate(0, 0, -40)
		}
		put(core.Title{Key: core.EpisodeKey(id, 1, n+1), Type: core.TypeEpisode, ShowKey: show.Key, ParentKey: season.Key, ShowTitle: show.Title, ShowYear: 2025, ShowIDs: show.IDs,
			Season: 1, Episode: n + 1, Title: name, Language: "en", Year: released.Year(), Released: released, Runtime: 45 * time.Minute, Cast: show.Cast})
	}
	copyOf(2)
	waiting := core.EpisodeKey(id, 1, 3)
	begin := func() {
		t.Helper()
		if err := a.state.Progress(ctx, viewer.ID, waiting, 12*time.Minute, 45*time.Minute, "paused"); err != nil {
			t.Fatal(err)
		}
	}
	stored := func() {}
	if !later {
		// Somebody else writes for as long as the first pages are read, so the position
		// isn't stored yet.
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES('writer-held','1')`); err != nil {
			t.Fatal(err)
		}
		stored = func() { _ = tx.Rollback() }
		defer stored()
		begin()
	}
	a.publishLibrarySections()
	ask := mountApps(t, a, viewer)
	read := func(app, method, path, body string) string {
		t.Helper()
		code, answer := ask(app, method, path, body)
		if code != 200 {
			t.Errorf("%s %s: %d %.300s", app, path, code, answer)
		}
		return answer
	}
	idOf := func(body, name string) string { t.Helper(); return idNamed(t, body, name) }
	series := map[string]string{}
	for _, app := range []string{"jellyfin", "emby"} {
		series[app] = idOf(read(app, "GET", "/Items?Recursive=true&IncludeItemTypes=Series&Limit=5", ""), show.Title)
	}
	series["vela"] = idOf(read("vela", "POST", "/vela/v0/search", `{"mode":"typeahead","intent":"submitted","generation":1,"cursor":"","idempotencyKey":"begun","query":"Copper Harbour"}`), show.Title)
	home := map[string]string{"plex": "/hubs/continueWatching/items", "jellyfin": "/Items/Resume?Limit=20&MediaTypes=Video", "emby": "/Items/Resume?Limit=20&MediaTypes=Video",
		"silo": "/api/v2/home/layout?include_items=2", "vela": "/vela/v0/bootstrap?limit=100"}
	// open opens what a person opens; each page has to open at the first try.
	open := func() (bodies map[string]string) {
		t.Helper()
		bodies = map[string]string{}
		for app, path := range home {
			bodies[app] = read(app, "GET", path, "")
		}
		read("plex", "GET", "/library/onDeck", "")
		read("plex", "GET", "/hubs", "")
		read("plex", "GET", "/library/metadata/"+show.Key.String()+"/children", "")
		read("vela", "GET", "/vela/v0/titles/"+series["vela"], "")
		person := core.FacetID("person", "77")
		read("vela", "GET", "/vela/v0/people/"+person, "")
		read("vela", "GET", "/vela/v0/people/"+person+"/titles", "")
		read("vela", "GET", "/vela/v0/titles/"+series["vela"]+"/children", "")
		for _, app := range []string{"jellyfin", "emby"} {
			read(app, "GET", "/Shows/NextUp?SeriesId="+series[app], "")
			read(app, "GET", "/Shows/"+series[app]+"/Episodes", "")
			bodies[app+" series"] = read(app, "GET", "/Items/"+series[app], "")
		}
		return bodies
	}
	keeps := func(when string, count int) {
		t.Helper()
		bodies := open()
		for app := range home {
			if !strings.Contains(bodies[app], "Reel Waiting") {
				t.Errorf("%s, %s: the begun episode isn't on Home", when, app)
			}
		}
		for _, app := range []string{"jellyfin", "emby"} {
			var item struct {
				RecursiveItemCount int
				UserData           struct{ UnplayedItemCount int }
			}
			_ = json.Unmarshal([]byte(bodies[app+" series"]), &item)
			if item.RecursiveItemCount != count || item.UserData.UnplayedItemCount != count {
				t.Errorf("%s, %s: %d of %d episodes unwatched, want %d of %d", when, app, item.UserData.UnplayedItemCount, item.RecursiveItemCount, count, count)
			}
		}
	}
	if later {
		// Who has begun what is remembered for some seconds. Until then every page
		// opens without the episode, not with it here and without it there.
		open()
		begin()
		open()
		if err := a.state.Unscrobble(ctx, viewer.ID, waiting); err != nil {
			t.Fatal(err)
		}
		open()
		return
	}
	keeps("begun", 3)
	stored()
	keeps("once more", 3)
	copyOf(3)
	keeps("with its copy", 3)
}
