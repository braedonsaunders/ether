package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// Continue Watching covers every library a viewer can open in every app, as it
// does in Plex whichever libraries are pinned. Jellyfin and Emby viewers can
// leave a library off their home screen; its titles still resume.
func TestContinueWatchingCoversEveryLibraryInEveryApp(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := local.CreateViewer(ctx, "many-libraries", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.ActiveUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	var views []string
	var want []core.RatingKey
	for n, genre := range []string{"Animation", "Drama", "Comedy"} {
		lib, err := a.libraries.Create(ctx, genre+" films", core.TypeMovie, libraryRules(core.Filter{Type: core.TypeMovie, Genres: []string{genre}}), "hide", core.Presentations{
			Plex: &core.PlexPresentation{Base: "movie"}, MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "movies"},
			Vela: &core.VelaPresentation{Type: "movies"}, Silo: &core.SiloPresentation{Type: "movies"}, Stremio: &core.StremioPresentation{Type: "movie"},
		})
		if err != nil {
			t.Fatal(err)
		}
		view, err := ids.GUID(ids.View, int64(lib.ID))
		if err != nil {
			t.Fatal(err)
		}
		views = append(views, view)
		key := core.MovieKey(int64(88100 + n))
		if err := a.catalog.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(88100 + n)}, Title: genre + " film",
			Genres: []string{genre}, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Runtime: time.Hour}, true); err != nil {
			t.Fatal(err)
		}
		if err := a.state.Progress(ctx, viewer.ID, key, 10*time.Minute, time.Hour, "paused"); err != nil {
			t.Fatal(err)
		}
		want = append(want, key)
	}
	slices.Sort(want)
	// The built-in libraries are off, so only the genre libraries hold the films.
	for _, id := range []core.LibraryID{core.LibraryMovies, core.LibraryShows} {
		if err := a.libraries.SetHidden(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.state.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for _, protocol := range []core.Protocol{"plex", "jellyfin", "emby", "vela", "silo", "stremio"} {
		t.Run(string(protocol), func(t *testing.T) {
			exp, err := a.newSurfaceExperience(protocol)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := exp.Rows(ctx, frontend.RowRequest{Viewer: viewer, Device: core.Device{ID: "every-library", Product: "TV"},
				Placement: frontend.PlacementHome, Purpose: frontend.RowContinue, Limit: 12})
			if err != nil {
				t.Fatal(err)
			}
			var got []core.RatingKey
			for _, row := range rows {
				for _, entry := range row.Entries {
					if entry.Title != nil {
						got = append(got, entry.Title.Key)
					}
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("Continue Watching = %v, want %v", got, want)
			}
		})
	}

	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol)+" with libraries hidden", func(t *testing.T) {
			inst, err := a.frontends.registry.Mount(ctx, protocol)
			if err != nil {
				t.Fatal(err)
			}
			defer a.frontends.registry.Unmount(ctx, protocol)
			token := ""
			call := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
				r.RemoteAddr = "192.0.2.20:1234"
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="every-library-http", Token=%q`, token))
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				return w
			}
			var auth struct {
				AccessToken string
				User        struct {
					ID string `json:"Id"`
				}
			}
			login := call(http.MethodPost, "/Users/AuthenticateByName", `{"Username":"many-libraries","Pw":"password-1234"}`)
			if err := json.Unmarshal(login.Body.Bytes(), &auth); login.Code != http.StatusOK || err != nil {
				t.Fatalf("login %d: %s", login.Code, login.Body)
			}
			token = auth.AccessToken
			hidden, err := json.Marshal(map[string]any{"MyMediaExcludes": views[1:], "LatestItemsExcludes": views[1:]})
			if err != nil {
				t.Fatal(err)
			}
			if w := call(http.MethodPost, "/Users/"+auth.User.ID+"/Configuration", string(hidden)); w.Code != http.StatusNoContent {
				t.Fatalf("hide libraries: %d %s", w.Code, w.Body)
			}
			w := call(http.MethodGet, "/Users/"+auth.User.ID+"/Items/Resume?MediaTypes=Video&Limit=12", "")
			var page struct {
				Items []struct {
					ID string `json:"Id"`
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &page); w.Code != http.StatusOK || err != nil {
				t.Fatalf("resume %d: %s", w.Code, w.Body)
			}
			var got, wantIDs []string
			for _, item := range page.Items {
				got = append(got, item.ID)
			}
			for _, key := range want {
				wantIDs = append(wantIDs, ids.RatingKeyGUID(key))
			}
			slices.Sort(got)
			slices.Sort(wantIDs)
			if protocol == "jellyfin" && !slices.Equal(got, wantIDs) || len(got) != len(wantIDs) {
				t.Errorf("Resume = %v, want %v", got, wantIDs)
			}
		})
	}
}
