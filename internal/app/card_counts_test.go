package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// Jellyfin's and Emby's list of series comes without the numbers on its cards when they
// take too long to count: the fields are left out, never 0, and nothing says that a series
// hasn't been watched. Its date stays, by which apps that keep the list tell what is new.
// The next opening has the numbers.
func TestSeriesListsComeWithoutTheirLateNumbers(t *testing.T) {
	defer func(patience time.Duration) { cardCountsPatience = patience }(cardCountsPatience)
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
	signedIn := begunIdentity{frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
		ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
			return viewer, time.Time{}, nil
		},
	}}
	aired := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -400)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	add := func(first int64) {
		for show := first; show < first+3; show++ {
			key := core.ShowKey(show)
			titles := []core.Title{
				{Key: key, Type: core.TypeShow, Title: fmt.Sprint("Series ", show), Year: 2024, Language: "en", IDs: core.IDs{TMDB: show}, Released: aired},
				{Key: core.SeasonKey(show, 1), Type: core.TypeSeason, ShowKey: key, Season: 1, Title: "Season 1", Released: aired},
				{Key: core.EpisodeKey(show, 1, 1), Type: core.TypeEpisode, ShowKey: key, Season: 1, Episode: 1, Title: "One", Released: aired},
				{Key: core.EpisodeKey(show, 1, 2), Type: core.TypeEpisode, ShowKey: key, Season: 1, Episode: 2, Title: "Two", Released: aired},
			}
			if show == first+1 {
				// It aired today and nobody has a copy of it yet, so it is in no list and no count.
				titles = append(titles, core.Title{Key: core.EpisodeKey(show, 1, 3), Type: core.TypeEpisode, ShowKey: key, Season: 1, Episode: 3, Title: "Waiting", Released: today})
			}
			for _, title := range titles {
				if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.state.ScrobbleMany(ctx, viewer.ID, []core.RatingKey{core.EpisodeKey(show, 1, 1)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(100)
	// The first one has been watched to the end.
	if err := a.state.ScrobbleMany(ctx, viewer.ID, []core.RatingKey{core.EpisodeKey(100, 1, 2)}); err != nil {
		t.Fatal(err)
	}
	a.publishLibrarySections()
	shows := 3
	for app, f := range map[core.Protocol]frontend.Frontend{"jellyfin": mediabrowser.Jellyfin{MachineID: "late"}, "emby": mediabrowser.Emby{MachineID: "late"}} {
		t.Run(string(app), func(t *testing.T) {
			// Series that nobody has counted yet.
			add(int64(1000 * shows))
			shows += 3
			exp, err := a.newSurfaceExperience(app)
			if err != nil {
				t.Fatal(err)
			}
			inst, err := f.Mount(ctx, frontend.Host{Identity: signedIn, Sessions: frontendtest.Sessions{}, Experience: exp})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = inst.Close(context.Background()) }()
			h := catalogueDeadline(string(app), inst.Handler(), nil, nil, nil, nil)
			get := func(path string) []map[string]any {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("X-Emby-Token", "fixture")
				r.Header.Set("X-Emby-Device-Id", "late")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var page struct{ Items []map[string]any }
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
					t.Fatalf("%s: %d %.300s", path, w.Code, w.Body)
				}
				return page.Items
			}
			open := func(patience time.Duration) (items []map[string]any) {
				t.Helper()
				// A title that something else has read has its numbers already.
				if idle := a.catalog.BackgroundIdle(); idle != nil {
					<-idle
				}
				a.catalog.ClearTitleSnapshots()
				cardCountsPatience = patience
				items = get("/Items?Recursive=true&IncludeItemTypes=Series&SortBy=SortName&Limit=1000&Fields=ChildCount,RecursiveItemCount,DateCreated&EnableUserData=true")
				if len(items) != shows {
					t.Fatalf("%d series, want %d", len(items), shows)
				}
				return items
			}
			numbers := func(item map[string]any) [4]any {
				state, _ := item["UserData"].(map[string]any)
				return [4]any{item["ChildCount"], item["RecursiveItemCount"], state["UnplayedItemCount"], item["DateCreated"]}
			}
			without, dates := 0, map[any]any{}
			for _, item := range open(0) {
				got := numbers(item)
				dates[item["Id"]] = got[3]
				if state, there := item["UserData"].(map[string]any); got[3] == nil || there && state["Played"] == false && got[2] == nil {
					t.Errorf("%v has the date %v and is called unwatched: %v", item["Name"], got[3], state)
				}
				if got == [4]any{3: got[3]} {
					without++
				} else if got[0] != 1.0 || got[1] != 2.0 || got[2] == nil { // else something had read it before
					t.Errorf("%v has the numbers %v, want none", item["Name"], got)
				}
			}
			// The series whose numbers are late takes nothing off them, and its waiting
			// episode stays away.
			if episodes := get("/Items?Recursive=true&IncludeItemTypes=Episode&Limit=1000"); len(episodes) != 2*shows {
				t.Errorf("%d episodes behind the page without numbers, want %d", len(episodes), 2*shows)
			}
			if without == 0 {
				t.Error("no series came without its numbers")
			}
			for _, item := range open(time.Hour) {
				unwatched := 1.0
				if item["Name"] == "Series 100" {
					unwatched = 0
				}
				if got := numbers(item); got != [4]any{1.0, 2.0, unwatched, dates[item["Id"]]} {
					t.Errorf("%v has the numbers %v at the next opening, want 1 season, 2 episodes, %v unwatched and the date %v", item["Name"], got, unwatched, dates[item["Id"]])
				}
				if state, _ := item["UserData"].(map[string]any); state["Played"] != (unwatched == 0) {
					t.Errorf("%v with %v unwatched episodes: %v", item["Name"], unwatched, state)
				}
			}
		})
	}
}
