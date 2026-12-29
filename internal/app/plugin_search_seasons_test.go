package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A plugin's series is not in the catalogue. Its seasons and episodes are found
// all the same, in every app, and a share decides over them by their own rating.
func TestPluginSeriesSeasonsAndEpisodesStayInSearch(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppIn(t, t.TempDir(), true, Options{fixtureDisablePluginWriteChunkBudget: true}, nil)
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Files: map[string][]byte{"dist/plugin.js": []byte(`function handle(req) { return {status: 200, body: {status: "ok"}}; }`)}, Manifest: []byte(`{
		"id": "community.example.serials", "version": "1.0.0", "name": "Serials", "description": "Serials for a search",
		"ether": {"protocol": 1, "kind": "content", "summary": "Serials",
			"settings": {"fields": [{"key": "globalSearch", "kind": "bool", "label": "Include in global search", "default": true}]},
			"search": {"globalSetting": "globalSearch"},
			"runtime": {"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": ["catalog_provider", "kind_resolver"],
			"contributes": {"mediaKinds": [{"key": "serial", "label": "Serials", "library": {"name": "Serials"},
				"levels": [{"key": "series", "label": "Series"}, {"key": "season", "label": "Season", "parent": "series"}, {"key": "episode", "label": "Episode", "parent": "season", "playable": true}],
				"fields": [{"key": "contentRating", "type": "string", "label": "Rating"}],
				"present": {"plex": {"base": "show"}, "mediaBrowser": {"collectionType": "tvshows", "itemTypes": {"series": "Series", "season": "Season", "episode": "Episode"}}, "silo": {"type": "Series"}},
				"browse": {"search": true}, "sync": {"mode": "push"}}]}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	rated := func(rating string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"contentRating": json.RawMessage(`"` + rating + `"`)}
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, "community.example.serials", "serial", []core.KindItem{
		{ID: "s", Level: "series", Title: "Lantern Street", Year: 2001, Released: 1704067200, Fields: rated("TV-14")},
		{ID: "s1", Level: "season", ParentID: "s", Index: 1, Title: "Lantern Winter", Year: 2001, Released: 1704067200, Fields: rated("TV-14")},
		{ID: "s1e1", Level: "episode", ParentID: "s1", Index: 1, Title: "Lantern Night", Year: 2001, Released: 1704067200, Playable: true, Fields: rated("TV-14")},
		{ID: "s1e2", Level: "episode", ParentID: "s1", Index: 2, Title: "Lantern Cellar", Year: 2001, Released: 1704067200, Playable: true, Fields: rated("NC17")},
	}); err != nil {
		t.Fatal(err)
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
		if app == "vela" {
			if _, err = grants.IssueRefresh(ctx, app, tokens[app], device); err != nil {
				t.Fatal(err)
			}
		}
	}
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	a.frontends.start(ctx, server.Listener.Addr())
	call := func(method, path, body string, head map[string]string) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		for k, v := range head {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %.400s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	all := []string{"Lantern Street", "Lantern Winter", "Lantern Night", "Lantern Cellar"}
	found := func() map[string][]string {
		answers := map[string]string{
			"plex": call(http.MethodGet, "/hubs/search?query=lantern&limit=20", "", map[string]string{"X-Plex-Token": "test-owner", "X-Plex-Client-Identifier": "p"}),
			"vela": call(http.MethodPost, "/vela/v0/search", `{"idempotencyKey":"k","query":"lantern","mode":"fast","limit":20}`,
				map[string]string{"Authorization": "Bearer " + tokens["vela"], "X-Vela-Device-Id": "d-vela"}),
			"jellyfin": call(http.MethodGet, "/jellyfin/Items?searchTerm=lantern&recursive=true&includeItemTypes=Series,Season,Episode&limit=20", "",
				map[string]string{"X-Emby-Token": tokens["jellyfin"]}),
		}
		out := map[string][]string{}
		for app, body := range answers {
			for _, name := range all {
				if strings.Contains(body, name) {
					out[app] = append(out[app], name)
				}
			}
		}
		return out
	}
	check := func(want []string) {
		t.Helper()
		for app, names := range found() {
			if !slices.Equal(names, want) {
				t.Errorf("%s finds %q, want %q", app, names, want)
			}
		}
	}
	check(all)
	a.safety.SetPlexShare(func(*core.User) safety.PlexShare { return safety.PlexShare{FilterTelevision: "contentRating!=NC-17"} })
	check(all[:3])
}
