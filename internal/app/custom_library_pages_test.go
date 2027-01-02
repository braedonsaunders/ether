package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// A viewer allowed only one of the owner's own libraries must be able to use
// the pages of a title in it, and none of a title outside it.
func TestCustomLibraryViewerTitlePages(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := local.CreateViewer(ctx, "limited-viewer", "password-1234")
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
	present := core.Presentations{
		Plex:         &core.PlexPresentation{Base: "show"},
		MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "tvshows"},
		Vela:         &core.VelaPresentation{Type: "shows"},
		Silo:         &core.SiloPresentation{Type: "tvshows"},
	}
	allowed, err := a.libraries.Create(ctx, "Animation shows", core.TypeShow, libraryRules(core.Filter{Type: core.TypeShow, Genres: []string{"Animation"}}), "hide", present)
	if err != nil {
		t.Fatal(err)
	}
	viewer.AllowedLibraries = []core.LibraryID{allowed.ID}
	if err := a.users.UpdateUser(ctx, *viewer); err != nil {
		t.Fatal(err)
	}
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	seed := func(n int64, genre string) core.RatingKey {
		t.Helper()
		show := core.ShowKey(n)
		for _, title := range []core.Title{
			{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: n}, Title: "Lighthouse " + genre, Genres: []string{genre}, Released: released},
			{Key: core.EpisodeKey(n, 1, 1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "Pilot", Released: released},
		} {
			if err := a.catalog.UpsertTitle(ctx, title, title.Type == core.TypeShow); err != nil {
				t.Fatal(err)
			}
			if _, err := a.db.ExecContext(ctx, `UPDATE catalog_titles SET detail=1,detail_at=? WHERE key=?`, time.Now().Unix(), title.Key); err != nil {
				t.Fatal(err)
			}
		}
		return show
	}
	inside, outside := seed(77251, "Animation"), seed(77252, "Drama")
	for _, key := range []core.RatingKey{inside, outside} {
		if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord) VALUES(?,9001,'Ada Actor','Hero','cast',0)`, key); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		key core.RatingKey
		ok  bool
	}{{inside, true}, {outside, false}} {
		user, err := a.users.ActiveUser(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.watchlist.Remind(ctx, user, tc.key); (err == nil) != tc.ok {
			t.Errorf("watchlist: permitted=%t, got error %v", tc.ok, err)
		}
		items, err := a.watchlist.Items(ctx, user)
		if err != nil || len(items) != 1 {
			t.Errorf("watchlist after permitted=%t: %d items, error %v", tc.ok, len(items), err)
		}
	}

	for _, hidden := range []bool{false, true} {
		for _, id := range []core.LibraryID{core.LibraryMovies, core.LibraryShows} {
			if err := a.libraries.SetHidden(ctx, id, hidden); err != nil {
				t.Fatal(err)
			}
		}
		inst, err := a.frontends.registry.Mount(ctx, "jellyfin")
		if err != nil {
			t.Fatal(err)
		}
		call := func(method, path, body, token string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.RemoteAddr = "192.0.2.21:1234"
			r.Header.Set("Authorization", `MediaBrowser Client="TV", DeviceId="custom-library-pages", Token="`+token+`"`)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			return w
		}
		login := call(http.MethodPost, "/Users/AuthenticateByName", `{"Username":"limited-viewer","Pw":"password-1234"}`, "")
		var auth struct {
			AccessToken string
			User        struct{ Id string }
		}
		if err := json.Unmarshal(login.Body.Bytes(), &auth); login.Code != http.StatusOK || err != nil {
			t.Fatalf("login %d: %s", login.Code, login.Body)
		}
		for _, tc := range []struct {
			name string
			key  core.RatingKey
			ok   bool
		}{{"inside", inside, true}, {"outside", outside, false}} {
			item := ids.RatingKeyGUID(tc.key)
			for page, req := range map[string][2]string{
				"detail":    {http.MethodGet, "/Users/" + auth.User.Id + "/Items/" + item},
				"seasons":   {http.MethodGet, "/Shows/" + item + "/Seasons?userId=" + auth.User.Id},
				"favourite": {http.MethodPost, "/Users/" + auth.User.Id + "/FavoriteItems/" + item},
				"similar":   {http.MethodGet, "/Items/" + item + "/Similar?userId=" + auth.User.Id},
			} {
				w := call(req[0], req[1], "", auth.AccessToken)
				t.Logf("builtins-hidden=%t %s %s: HTTP %d", hidden, tc.name, page, w.Code)
				if tc.ok && w.Code != http.StatusOK {
					t.Errorf("builtins-hidden=%t: %s of a permitted title: HTTP %d", hidden, page, w.Code)
				}
				if !tc.ok && w.Code == http.StatusOK && page != "similar" {
					t.Errorf("builtins-hidden=%t: %s of a title outside the library: HTTP 200", hidden, page)
				}
			}
		}
		list := call(http.MethodGet, "/Users/"+auth.User.Id+"/Items?Filters=IsFavorite&Recursive=true&IncludeItemTypes=Series", "", auth.AccessToken)
		if !strings.Contains(list.Body.String(), ids.RatingKeyGUID(inside)) || strings.Contains(list.Body.String(), ids.RatingKeyGUID(outside)) {
			t.Errorf("builtins-hidden=%t: favourites list: HTTP %d %s", hidden, list.Code, list.Body)
		}
		detail := call(http.MethodGet, "/Users/"+auth.User.Id+"/Items/"+ids.RatingKeyGUID(inside), "", auth.AccessToken)
		var page struct{ People []struct{ Id string } }
		if err := json.Unmarshal(detail.Body.Bytes(), &page); err != nil || len(page.People) == 0 {
			t.Fatalf("builtins-hidden=%t: no cast on the detail page: %v", hidden, err)
		}
		person := page.People[0].Id
		actor := call(http.MethodGet, "/Users/"+auth.User.Id+"/Items/"+person, "", auth.AccessToken)
		if actor.Code != http.StatusOK {
			t.Errorf("builtins-hidden=%t: actor page: HTTP %d", hidden, actor.Code)
		}
		credits := call(http.MethodGet, "/Users/"+auth.User.Id+"/Items?PersonIds="+person+"&Recursive=true&IncludeItemTypes=Series", "", auth.AccessToken)
		if !strings.Contains(credits.Body.String(), ids.RatingKeyGUID(inside)) || strings.Contains(credits.Body.String(), ids.RatingKeyGUID(outside)) {
			t.Errorf("builtins-hidden=%t: actor's titles: HTTP %d %s", hidden, credits.Code, credits.Body)
		}
		a.frontends.registry.Unmount(ctx, "jellyfin")
	}
}
