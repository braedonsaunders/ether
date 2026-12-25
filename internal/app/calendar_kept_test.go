package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/calendar"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// The page as the console gets it, with films shown once they are out at home. What is
// kept is there before that, at its home date or else its cinema date, for those whose
// rules allow it; with Keep off, or without the permission, nothing says what is kept.
// Looking makes nobody follow anything.
func TestCalendarShowsWhatIsKept(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Keep.Enabled = true
		c.Availability.Mode = config.ModeDigital
		c.Catalog.Exclusions = []core.LibraryExclusion{{Name: "Horror", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Horror"]`)}}}}
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	child, err := local.CreateViewer(ctx, "kid", "fixture-secret-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.users.UpdateUser(ctx, core.User{ID: child, MaxContentRating: "PG"}); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := func(n int) time.Time { return today.AddDate(0, 0, n) }
	kept := func(k keep.Keep) int64 {
		t.Helper()
		k.Profile = "HD"
		k, err := a.keepRunner.Store.Add(ctx, k, keep.Reason{Reason: keep.ReasonOwner, Source: "1"})
		if err != nil {
			t.Fatal(err)
		}
		if k.Scope != keep.ScopeShow {
			if _, err := a.keepRunner.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd, Status: keep.JobParked, Outcome: keep.JobUnreleased, WaitUntil: day(60)}); err != nil {
				t.Fatal(err)
			}
		}
		return k.ID
	}
	film := func(n int64, title, rating string, cinema, home time.Time) core.RatingKey {
		key := core.MovieKey(n)
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,year,released_ts,runtime_sec,content_rating,browsable,detail) VALUES(?,'movie',?,?,?,?,?,6000,?,1,1)`,
			key, n, title, title, cinema.Year(), cinema.Unix(), rating)
		earliest := int64(0)
		if !home.IsZero() {
			earliest = home.Unix()
			exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, key, earliest)
		}
		exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts,theatrical) VALUES(?,1,?,1)`, key, earliest)
		return key
	}
	kept(keep.Keep{TitleKey: film(9101, "Paper Harbour", "PG", day(-40), day(10))})
	kept(keep.Keep{TitleKey: film(9102, "Glass Orchard", "R", day(5), time.Time{})})
	film(9103, "Nobody Keeps It", "PG", day(-40), day(10))
	kept(keep.Keep{TitleKey: film(9104, "Later At Home", "PG", day(3), day(90))})
	hidden := film(9105, "Hidden By A Rule", "PG", day(-40), day(10))
	exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,'Horror')`, hidden)
	kept(keep.Keep{TitleKey: hidden})
	users, err := a.users.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if u.IsOwner {
			exec(`INSERT INTO watchlist_items(user_id,item_key,source,title,added) VALUES(?,?,'test','x',1)`, u.ID, film(9106, "Only On A List", "PG", day(0), day(0)))
		}
	}
	// One episode of a show that nobody keeps.
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,content_rating,browsable,detail) VALUES(?,'show',9300,'Little Engines','Little Engines','PG',1,1)`, core.ShowKey(9300))
	for n := 1; n <= 2; n++ {
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,show_key,show_title,season,episode,released_ts,content_rating,browsable,detail) VALUES(?,'episode',?,'x',?,'Little Engines',1,?,?,'PG',1,1)`, core.EpisodeKey(9300, 1, n), 700+n, core.ShowKey(9300), n, day(8).Unix())
	}
	alone := kept(keep.Keep{TitleKey: core.EpisodeKey(9300, 1, 2)})
	exec(`UPDATE keep_bindings SET story='tmdb:702' WHERE keep_id=?`, alone)
	show := core.ShowKey(9200)
	exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,content_rating,browsable,detail) VALUES(?,'show',9200,'Night Desk','Night Desk','PG',1,1)`, show)
	id := kept(keep.Keep{TitleKey: show, Scope: keep.ScopeShow, Monitor: json.RawMessage(`{"seasons":[2]}`)})
	for season := 1; season <= 2; season++ {
		key := core.EpisodeKey(9200, season, 1)
		exec(`INSERT INTO catalog_titles(key,type,title,show_key,show_title,season,episode,released_ts,content_rating,browsable,detail) VALUES(?,'episode','x',?,'Night Desk',?,1,?,'PG',1,1)`, key, show, season, day(7).Unix())
		exec(`INSERT INTO keep_members(show_id,title_key,season,episode,airs_at,dated) VALUES(?,?,?,1,?,1)`, id, key, season, day(7).UnixMilli())
	}
	follows := func() (n int) {
		t.Helper()
		if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM calendar_follow`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	load := func(token, query string) map[string]string {
		t.Helper()
		req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost/ether/api/calendar/?from=%s&to=%s&tz=UTC%s", today.Format(time.DateOnly), day(30).Format(time.DateOnly), query), nil)
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("X-Plex-Token", token)
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		var r calendar.Response
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil || w.Code != 200 {
			t.Fatal(w.Code, err, w.Body.String())
		}
		got := map[string]string{}
		for _, e := range r.Entries {
			at, _ := time.Parse(time.DateOnly, e.Date)
			got[fmt.Sprintf("%s %d", e.Title, e.Season)] = fmt.Sprintf("+%d %s %s", int(at.Sub(today).Hours()/24), e.Release, e.Kept)
		}
		return got
	}
	before := follows()
	film1, film2, episode := "+10 digital unreleased", "+5 cinema unreleased", "+7  unreleased"
	single, listed := "+8  unreleased", "+0  "
	for query, want := range map[string]map[string]string{
		"":                               {"Paper Harbour 0": film1, "Glass Orchard 0": film2, "Night Desk 2": episode, "Little Engines 1": single, "Only On A List 0": listed},
		"&kept=only":                     {"Paper Harbour 0": film1, "Glass Orchard 0": film2, "Night Desk 2": episode, "Little Engines 1": single},
		fmt.Sprintf("&viewer=%d", child): {"Paper Harbour 0": film1, "Night Desk 2": episode, "Little Engines 1": single},
		"&movies=hidden":                 {"Night Desk 2": episode, "Little Engines 1": single},
	} {
		if got := load("test-owner", query); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%q: %v, want %v", query, got, want)
		}
	}
	// The first is hidden everywhere else until it is out at home.
	if got, err := a.catalog.Get(ctx, core.MovieKey(9101)); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("the catalogue shows it: %v, %v", got, err)
	}
	if n := follows(); n != before {
		t.Errorf("looking changed what is followed: %d, before %d", n, before)
	}
	// An administrator, by what their role has.
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		permissions []string
		sees        int
	}{{[]string{"library.view"}, 1}, {[]string{"library.view", "sources.view"}, 5}} {
		member, err := local.CreateViewer(ctx, fmt.Sprint("helper", tc.sees), "fixture-secret-1")
		if err != nil {
			t.Fatal(err)
		}
		role, err := a.administrators().SaveRole(ctx, admins.Role{Name: fmt.Sprint("Role ", tc.sees), Color: "#336699", Permissions: tc.permissions})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
		if err := a.administrators().SetMember(ctx, member, role.ID); err != nil {
			t.Fatal(err)
		}
		token, err := grants.Issue(ctx, member, nil, admins.Surface, core.Device{ID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if got := load(token, ""); len(got) != tc.sees {
			t.Errorf("%v: %v, want %d entries", tc.permissions, got, tc.sees)
		}
	}
	for name, tc := range map[string]struct {
		access admin.Access
		sees   bool
	}{
		"nobody":           {},
		"owner":            {admin.Access{Owner: true}, true},
		"library only":     {admin.Access{Admins: true, AdministratorID: 3, AdminsRole: admins.Role{Permissions: []string{"library.view"}}}, false},
		"library, sources": {admin.Access{Admins: true, AdministratorID: 3, AdminsRole: admins.Role{Permissions: []string{"library.view", "sources.view"}}}, true},
	} {
		if sees := a.calendarKept(tc.access) != nil; sees != tc.sees {
			t.Errorf("%s sees what is kept: %v", name, sees)
		}
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.Keep.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := load("test-owner", ""); len(got) != 1 {
		t.Errorf("with Keep off: %v", got)
	}
}
