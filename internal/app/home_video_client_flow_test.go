package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomeVideoSearchAndContinueAcrossClientRoutes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	opts := serverStoreOptions(false)
	opts.DataDir, opts.Logger = dir, quietLog()
	beforeUpgrade := store.WithMigrationCeiling(ctx, map[string]int{
		"availability_console_reads": 0, "availability_title_checks_retired": 0,
	})
	db, _, err := store.OpenWith(beforeUpgrade, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	a := setupTestAppIn(t, dir, true, Options{
		fixtureDisableAvailability: true, fixtureEphemeralFrontendPorts: true,
	}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Frontends = map[string]config.Frontend{
			"plex":     {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
			"vela":     {Enabled: true},
		}
	})
	if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	fixture := seedHomeVideoFlow(t, a)
	present := libraries.DefaultCataloguePresentations(core.TypeMovie)
	present.Plex = nil
	if err := a.libraries.SetPresent(ctx, core.LibraryMovies, present); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Progress(ctx, fixture.viewer.ID, fixture.first, homeVideoResume, time.Hour, "paused"); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	a.frontends.control.Reconcile(a.frontends.ctx, a.cfg.Read())
	a.frontends.publishLibrarySections()

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := ids.GUID(ids.User, fixture.viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]map[string]string{
		"plex": {
			"X-Plex-Token": homeVideoPlexToken, "X-Plex-Product": "Plex for Mac",
			"X-Plex-Platform": "macOS", "X-Plex-Client-Identifier": "home-video-mac",
		},
	}
	for _, surface := range []string{"vela", "jellyfin", "emby"} {
		device := core.Device{ID: "fixture-home-video-" + surface}
		token, err := grants.Issue(ctx, fixture.viewer.ID, nil, surface, device)
		if err != nil {
			t.Fatal(err)
		}
		if surface == "vela" {
			if _, err := grants.IssueRefresh(ctx, surface, token, device); err != nil {
				t.Fatal(err)
			}
			headers[surface] = map[string]string{"Authorization": "Bearer " + token, "X-Vela-Device-Id": device.ID}
		} else {
			headers[surface] = map[string]string{
				"Authorization": fmt.Sprintf(`MediaBrowser Client="Fixture", Device="TV", DeviceId=%q, Version="10.9.0", Token=%q`, device.ID, token),
			}
		}
	}
	call := func(t *testing.T, surface, method, path, body string) []byte {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		r.Host, r.RemoteAddr = "localhost:32400", "127.0.0.1:40100"
		r.Header.Set("Accept", "application/json")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		for key, value := range headers[surface] {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if raw := w.Body.Bytes(); w.Code != http.StatusOK || !json.Valid(raw) {
			t.Fatalf("%s %s returned HTTP %d: %.1500s", method, path, w.Code, raw)
		}
		return w.Body.Bytes()
	}
	search := func(t *testing.T, surface, query string) string {
		t.Helper()
		switch surface {
		case "plex":
			return string(call(t, surface, http.MethodGet, "/hubs/search?query="+url.QueryEscape(query), ""))
		case "vela":
			body := fmt.Sprintf(`{"query":%q,"mode":"fast"}`, query)
			return string(call(t, surface, http.MethodPost, "/vela/v0/search", body))
		default:
			path := "/" + surface + "/Users/" + userID + "/Items?Recursive=true&SearchTerm=" + url.QueryEscape(query)
			return string(call(t, surface, http.MethodGet, path, ""))
		}
	}
	continueWatching := func(t *testing.T, surface string) []byte {
		t.Helper()
		switch surface {
		case "plex":
			return call(t, surface, http.MethodGet, "/hubs/home/continueWatching?count=12", "")
		case "vela":
			raw := call(t, surface, http.MethodGet, "/vela/v0/rows?placement=home", "")
			var page struct {
				Items []struct {
					Purpose frontend.RowPurpose
					Items   json.RawMessage
				}
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Items {
				if row.Purpose == frontend.RowContinue {
					return row.Items
				}
			}
			t.Fatalf("Vela Home has no Continue Watching row: %.1500s", raw)
			return nil
		case "jellyfin":
			path := "/jellyfin/UserItems/Resume?limit=12&mediaTypes=Video&userId=" + userID
			return call(t, surface, http.MethodGet, path, "")
		default:
			path := "/emby/Users/" + userID + "/Items/Resume?Limit=12&MediaTypes=Video"
			return call(t, surface, http.MethodGet, path, "")
		}
	}
	check := func(t *testing.T, pending bool) {
		t.Helper()
		if upgrade := store.OnlineUpgrade(ctx, a.db); upgrade.Pending() != pending {
			t.Fatalf("online upgrade pending=%t, want %t: %+v", upgrade.Pending(), pending, upgrade)
		}
		for _, surface := range []string{"plex", "jellyfin", "emby", "vela"} {
			t.Run(surface, func(t *testing.T) {
				movieSearchVisible := surface != "plex"
				if raw := search(t, surface, homeVideoMovieName); strings.Contains(raw, homeVideoMovieName) != movieSearchVisible {
					t.Errorf("search movie visibility (want visible=%t): %.1500s", movieSearchVisible, raw)
				}
				if raw := search(t, surface, homeVideoShowName); !strings.Contains(raw, homeVideoShowName) {
					t.Errorf("search missed the series: %.1500s", raw)
				}
				if raw := search(t, surface, homeVideoPersonalName); strings.Contains(raw, homeVideoPersonalName) ||
					strings.Contains(raw, fmt.Sprintf("%q", fixture.personal.String())) || strings.Contains(raw, ids.RatingKeyGUID(fixture.personal)) {
					t.Errorf("global search exposed the personal clip: %.1500s", raw)
				}
				movieKey, episodeKey := ids.RatingKeyGUID(fixture.movie), ids.RatingKeyGUID(fixture.first)
				if surface == "plex" {
					movieKey, episodeKey = fixture.movie.String(), fixture.first.String()
				}
				deck := string(continueWatching(t, surface))
				// Plex keeps the saved movie in the unscoped deck through
				// the mixed Home Video section even with Movies unpublished.
				if !strings.Contains(deck, fmt.Sprintf("%q", movieKey)) ||
					!strings.Contains(deck, fmt.Sprintf("%q", episodeKey)) || strings.Contains(deck, homeVideoPersonalName) {
					t.Errorf("unexpected Continue Watching membership: %.1500s", deck)
				}
			})
		}
		if upgrade := store.OnlineUpgrade(ctx, a.db); upgrade.Pending() != pending {
			t.Fatalf("client requests changed online upgrade pending state: %+v", upgrade)
		}
	}
	t.Run("pending", func(t *testing.T) { check(t, true) })
	if err := store.FinishOnlineUpgrade(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	t.Run("ready", func(t *testing.T) { check(t, false) })
}
