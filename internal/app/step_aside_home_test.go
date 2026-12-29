package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

// A film and a series that the owner's own server has just completed are on no Home any
// more, also not on one that was stored before.
func TestAStoredHomeLosesWhatTheOwnServerHas(t *testing.T) {
	film, series := core.MovieKey(3), core.ShowKey(3)
	otherFilm, otherSeries := core.MovieKey(4), core.ShowKey(4)
	for name, app := range map[string]core.Protocol{"plex": "plex", "plex, somebody with limits": "plex", "jellyfin": "jellyfin", "emby": "emby", "silo": "silo", "vela": "vela"} {
		t.Run(name, func(t *testing.T) {
			ctx, dir, now := t.Context(), t.TempDir(), time.Now()
			db, err := store.Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := perfharness.Generate(ctx, db, perfharness.Scale{Movies: 60, Shows: 12, SeasonsPerShow: 1, EpisodesPerSeason: 2, Viewers: 5}, now); err != nil {
				t.Fatal(err)
			}
			minted, err := perfharness.MintCredentials(ctx, db, 5)
			if err != nil || !minted[0].Owner {
				t.Fatalf("%+v, %v", minted, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE auth_users SET max_content_rating='R' WHERE id=?`, minted[1].ID); err != nil {
				t.Fatal(err)
			}
			db.Close()
			a := setupTestAppIn(t, dir, true, Options{CatalogNow: func() time.Time { return now }}, func(c *config.Config) {
				own := map[string]any{"port": float64(0), "discovery": false}
				c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "vela": {Enabled: true}, "jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}, "silo": {Enabled: true}}
			})
			if _, err := a.catalog.RebuildRank(ctx); err != nil {
				t.Fatal(err)
			}
			var page core.RowPage
			page.Key, page.ListOrder = core.PageHome, true
			for i, titles := range [][]core.RatingKey{{film, otherFilm, core.MovieKey(5)}, {series, otherSeries, core.ShowKey(5)}} {
				var keys []string
				for _, key := range titles {
					keys = append(keys, key.String())
				}
				c, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: []string{"Some films", "Some series"}[i], MediaType: []string{"movie", "show"}[i], Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}})
				if err != nil {
					t.Fatal(err)
				}
				page.Rows = append(page.Rows, core.Row{ID: []string{"raaaaaaaa", "rbbbbbbbb"}[i], Source: core.RowSource{Kind: "collection", Params: map[string]string{"collection": fmt.Sprint(c.ID)}},
					Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}}})
			}
			saveHomePage(t, a, minted[0].PlexToken, page)
			owner, err := a.users.Owner(ctx)
			if err != nil {
				t.Fatal(err)
			}
			c := newMountedClient(ctx, t, a, owner, app, "Player")
			if app == "plex" {
				c.headers["X-Plex-Token"] = minted[0].PlexToken
				if strings.Contains(name, "limits") {
					c.headers["X-Plex-Token"] = minted[1].PlexToken
				}
			}
			if app == "vela" {
				c.headers = map[string]string{"Authorization": "Bearer " + velaToken(ctx, t, a, owner), "X-Vela-Device-Id": "device"}
			}
			if app == "silo" {
				token := c.headers["Authorization"]
				token = token[strings.Index(token, `Token="`)+7 : len(token)-1]
				c.headers = map[string]string{"Authorization": "Bearer " + token, "X-Silo-Device-Id": "device", "X-Silo-Client": "tv"}
			}
			c.handler = a.frontends.control.listeners.observe(app, "", c.handler, nil)
			var pages []string
			var stats []*store.QueryStats
			asked := map[string]int64{} // by each page when it was opened last
			perfTestRequest = func(ctx context.Context, _ *http.Request) { stats = append(stats, store.QueryStatsFrom(ctx)) }
			defer func() { perfTestRequest = nil }()
			switch app {
			case "plex":
				pages = []string{"/hubs?count=20", "/hubs/promoted?count=20", "/hubs/sections/1?count=20", "/hubs/sections/2?count=20"}
			case "jellyfin", "emby":
				var views struct{ Items []struct{ Id, Name string } }
				if err := json.Unmarshal([]byte(c.call(http.MethodGet, "/UserViews", "")), &views); err != nil {
					t.Fatal(err)
				}
				for _, view := range views.Items {
					pages = append(pages, "/Items/Latest?Limit=100&ParentId="+view.Id, "/Items?Recursive=true&Limit=100&ParentId="+view.Id)
				}
			case "silo":
				pages = []string{"/api/v2/home/sections", "/api/v2/library/1/sections", "/api/v2/library/2/sections"}
			case "vela":
				pages = []string{"/vela/v0/bootstrap"}
			}
			shows := func(key core.RatingKey) []string {
				t.Helper()
				id := ids.RatingKeyGUID(key)
				if app == "plex" {
					id = `/library/metadata/` + key.String()
				}
				var on []string
				for _, page := range pages {
					stats = nil
					body := c.call(http.MethodGet, page, "")
					there := strings.Contains(body, id+`"`) || strings.Contains(body, id+`/`)
					if there {
						on = append(on, page)
					}
					asked[page] = stats[0].Queries()
				}
				return on
			}
			own := ownServer{t: t, a: a, app: app}
			own.has(otherFilm, core.EpisodeKey(3, 1, 1))
			var first map[string]int64
			for _, key := range []core.RatingKey{film, series, otherSeries} {
				if len(shows(key)) == 0 {
					t.Fatalf("%s is not on Home", key)
				}
				if first == nil {
					first = maps.Clone(asked)
				}
			}
			for range 2 { // It is stored now.
				shows(film)
			}
			stored := maps.Clone(asked)
			own.has(otherFilm, film, core.EpisodeKey(3, 1, 1), core.EpisodeKey(3, 1, 2))
			for i, key := range []core.RatingKey{film, series} {
				// Vela's apps can see no server of the owner's.
				if there := shows(key); (len(there) > 0) != (app == "vela") {
					t.Errorf("the next opening: %s is still on %q", key, there)
				}
				if i > 0 || app != "plex" {
					continue
				}
				// The titles on it are asked for again. Nobody waits for a new one.
				for page, built := range first {
					if asked[page] > stored[page]+(built-stored[page])/3 {
						t.Errorf("%s asks %d questions, a stored one %d and a new one %d", page, asked[page], stored[page], built)
					}
				}
			}
			if len(shows(otherSeries)) == 0 {
				t.Error("a series that only Ether has went too")
			}
		})
	}
}

// ownServer is a server of the owner's that apps of one kind see beside Ether, with what
// its last look has found.
type ownServer struct {
	t   *testing.T
	a   *App
	app core.Protocol
	rev int
}

func (o *ownServer) has(keys ...core.RatingKey) {
	o.t.Helper()
	ctx := o.t.Context()
	run := func(query string, args ...any) {
		o.t.Helper()
		if _, err := o.a.db.ExecContext(ctx, query, args...); err != nil {
			o.t.Fatal(err)
		}
	}
	o.rev++
	held := func() core.StepAsideHeld { return o.a.mediaServers.Held(o.app) }
	switch o.app {
	case "vela", "plex":
		held = o.a.plexStepAsideHeld
		if o.rev == 1 {
			run(`INSERT INTO plexwatch_pms(id,name,base_url,token,machine_id,step_aside) VALUES(1,'own','http://own.invalid','x','own',1)`)
		}
		run(`DELETE FROM plexwatch_pms_held`)
		for _, key := range keys {
			show, season, episode := core.RatingKey(0), 0, 0
			if key.Kind() == core.KindEpisode {
				show, season, episode = key.Parent().Parent(), key.Season(), key.Episode()
			}
			run(`INSERT INTO plexwatch_pms_held(server_id,rating_key,show_key,season,episode) VALUES(1,?,?,?,?)`, int64(key), int64(show), season, episode)
		}
		run(`UPDATE plexwatch_pms SET held_inventory_rev=held_inventory_rev+1`)
		o.a.plexServers.RefreshHeldReachability(ctx)
	default:
		type item struct{ Keys []core.RatingKey }
		items := map[string]item{}
		for _, key := range keys {
			items[key.String()] = item{[]core.RatingKey{key}}
		}
		snapshot, err := json.Marshal(items)
		if err != nil {
			o.t.Fatal(err)
		}
		if o.rev == 1 {
			run(`INSERT INTO media_servers(id,protocol,name,url,secret,step_aside) VALUES(1,?,'own','http://own.invalid','x',1)`, o.app)
		}
		run(`UPDATE media_servers SET snapshot=?,snapshot_rev=?`, string(snapshot), o.rev)
		if err := o.a.mediaServers.Reload(ctx); err != nil {
			o.t.Fatal(err)
		}
	}
	if got := len(held().Movies) + len(held().Episodes); got != len(keys) {
		o.t.Fatalf("%d of %d titles are held", got, len(keys))
	}
	// What the leader does with it.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	before := o.a.mediaServers.IndexRevision()
	go o.a.mediaServers.RunIndex(ctx, o.a.plexStepAsideHeld)
	reachSoon(o.t, func() bool { return o.a.mediaServers.IndexRevision() != before })
}

func reachSoon(t *testing.T, there func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Minute); !there(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never")
		}
	}
}

// saveHomePage saves the owner's layout of Home.
func saveHomePage(t *testing.T, a *App, token string, page core.RowPage) {
	t.Helper()
	call := func(method, match string, body []byte) []byte {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost/ether/api/pages/home", bytes.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1000"
		for name, value := range map[string]string{"Content-Type": "application/json", "X-Plex-Token": token, "X-Ether-Request": "1", "If-Match": match} {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		if a.Handler().ServeHTTP(w, r); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	var state struct{ Page core.RowPage }
	if err := json.Unmarshal(call(http.MethodGet, "", nil), &state); err != nil {
		t.Fatal(err)
	}
	page.Revision, page.ScopeBaseRevision = state.Page.Revision, state.Page.ScopeBaseRevision
	body, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, fmt.Sprintf(`"%d"`, page.Revision), body)
}
