package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestEpisodeRoutesDuringSeasonPublication(t *testing.T) {
	checkEpisodeRoutes(t, "silo")
}

func TestStremioJoinsSeasonPublication(t *testing.T) {
	checkEpisodeRoutes(t, "stremio")
}

func checkEpisodeRoutes(t *testing.T, publisher string) {
	t.Helper()
	ctx := t.Context()
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/season/") && (publisher != "stremio" || strings.Contains(r.URL.Path, "/season/2")) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		peopleFirstTMDB(w, r)
	}))
	t.Cleanup(provider.Close)
	t.Setenv("ETHER_TMDB_BASE_URL", provider.URL+"/3")
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Catalog.TMDBKey = "test-key"
		c.Catalog.TMDBDisabled = false
	})
	defer release()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const id = 7331
	show, season := core.ShowKey(id), core.SeasonKey(id, 1)
	day := time.Date(2021, 10, 29, 0, 0, 0, 0, time.UTC)
	seasons := 1
	if publisher == "stremio" {
		seasons = 2
	}
	if err := a.catalog.UpsertDetailedTitle(ctx, core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: "Series 7331", Released: day, ChildCount: seasons, LeafCount: 2 * seasons}); err != nil {
		t.Fatal(err)
	}
	for _, title := range []core.Title{
		{Key: season, Type: core.TypeSeason, ShowKey: show, Season: 1, Title: "Season 1", Released: day, ChildCount: 2},
		{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ShowKey: show, ParentKey: season, Season: 1, Episode: 1, Title: "Part 1", Released: day},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, false); err != nil {
			t.Fatal(err)
		}
	}
	if seasons == 2 {
		if err := a.catalog.UpsertTitle(ctx, core.Title{Key: core.SeasonKey(id, 2), Type: core.TypeSeason, ShowKey: show, Season: 2, Title: "Season 2", Released: day, ChildCount: 2}, false); err != nil {
			t.Fatal(err)
		}
	}
	a.publishLibrarySections()
	apps := episodeApps(t, a, viewer)
	guid := ids.RatingKeyGUID
	cases := []struct{ app, path string }{
		{"stremio", "/stremio/fixture/meta/series/tmdb:7331.json"},
		{"plex", "/library/metadata/" + show.String() + "/allLeaves"},
		{"jellyfin", "/Shows/" + guid(show) + "/Episodes"},
		{"emby", "/Shows/" + guid(show) + "/Episodes"},
		{"silo", "/api/v2/catalog/series/" + guid(show) + "/seasons/1/episodes"},
		{"vela", "/vela/v0/titles/" + guid(season) + "/children"},
		{"vela", "/vela/v0/titles/" + guid(season)},
		{"vela", "/vela/v0/titles/" + guid(show)},
	}
	// Start a real publication and exhaust only the list reader's wait.
	// The worker remains blocked until the selected reader joins the publication.
	cold := core.WithColdDetail(catalog.WithReadWaitBudget(ctx, 0), show)
	_, _ = a.catalog.Grandchildren(core.WithColdPublicationWait(core.WithCompleteEpisodeList(cold, show), 0), show)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("season fetch never started")
	}
	phases := []string{"pending", "cancel", "publish", "complete"}
	if publisher == "stremio" {
		phases = []string{"publish"}
	}
	for _, phase := range phases {
		if phase == "complete" {
			release() // Also publish when only the complete subtests are selected.
			waitUntil(t, "second episode published", func() bool {
				ep, e := a.catalog.CachedTitle(ctx, core.EpisodeKey(id, 1, 2))
				return e == nil && ep != nil
			})
		}
		for _, tc := range cases {
			if (phase == "cancel" || phase == "publish") && tc.app != publisher {
				continue
			}
			t.Run(phase+"/"+tc.app, func(t *testing.T) {
				read := catalog.WithReadWaitBudget(ctx, 0)
				switch phase {
				case "cancel", "publish":
					var cancel context.CancelFunc
					read, cancel = context.WithCancel(read)
					defer cancel()
					read = core.WithPublicationWaitScope(read, func(wait func() error) error {
						if phase == "cancel" {
							cancel()
						} else {
							release()
						}
						return wait()
					})
				case "pending":
					read = core.WithPublicationWaitScope(read, func(func() error) error { return core.ErrDetailPending })
				}
				r := httptest.NewRequest("GET", tc.path, nil).WithContext(read)
				for k, v := range map[string]string{"Accept": "application/json", "X-Plex-Token": "test-owner", "Authorization": "Bearer fixture", "X-Emby-Token": "fixture", "X-Emby-Device-Id": "begun", "X-Vela-Device-Id": "begun", "X-Silo-Device-Id": "begun", "X-Plex-Client-Identifier": "begun"} {
					r.Header.Set(k, v)
				}
				w := httptest.NewRecorder()
				apps[tc.app].ServeHTTP(w, r)
				b := w.Body.String()
				if phase == "pending" || phase == "cancel" {
					if tc.app == "silo" {
						if w.Code != http.StatusServiceUnavailable || strings.Contains(b, "Part 1") {
							t.Errorf("incomplete season: %d %.200s", w.Code, b)
						}
						return
					}
					if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
						t.Errorf("partial page is cacheable")
					}
					if tc.app == "vela" && (!strings.Contains(b, `"pending"`) || !strings.Contains(b, `"refreshAfterMs":2000`)) {
						t.Error("missing refresh signal")
					}
					if tc.app == "stremio" && !strings.Contains(b, `"cacheMaxAge":0`) {
						t.Error("missing zero cache age")
					}
				}
				if publisher == "stremio" && (strings.Count(b, `"season":2`) != 2 || strings.Contains(b, `"cacheMaxAge":0`)) {
					t.Errorf("expected both seasons without a fallback: %.900s", b)
				}
				if w.Code != 200 || !strings.Contains(b, "Part 1") || strings.Contains(b, "Part 2") != (phase == "complete" || phase == "publish") {
					t.Errorf("%s unexpected list: %d %.220s", tc.path, w.Code, b)
				}
			})
		}
	}
}
