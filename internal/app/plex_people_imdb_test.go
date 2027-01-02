package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// A Plex search shows the people of its films without their IMDb numbers, so it doesn't
// look them up: that is a table of its own and, on a slow disk, a wait for each person.
// Whether they are known changes nothing in what Plex gets, and a film's page of its own
// still knows them.
func TestPlexSearchAsksForNoPersonsIMDbNumber(t *testing.T) {
	paths := []string{"/library/search?query=fixture&limit=30&searchTypes=movies", "/library/search?query=fixture&limit=30&searchTypes=movies,tv", "/hubs/search?query=fixture&limit=10", "/search?query=fixture",
		"/library/sections/1/all?type=1", "/library/metadata/" + core.MovieKey(1).String(), "/hubs/search?query=somebody&limit=10"}
	uuids := regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)
	answers := func(numbers bool) []string {
		t.Helper()
		a := setupTestApp(t, true)
		// The first search reads the episodes whole and the next ones reuse them,
		// which must not end with the minute.
		a.catalog.FreezeCacheMinute()
		ctx := t.Context()
		if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
			t.Fatal(err)
		}
		seedMixedSearch(t, a, ctx, 3)
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := a.db.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		for n := range int64(5) {
			key := core.MovieKey(n + 1)
			exec(`INSERT INTO catalog_titles(key,type,title,sort_title,tmdb_id,released_ts,browsable,popularity) VALUES(?,'movie',?,?,?,1577836800,TRUE,?)`,
				key, fmt.Sprintf("Fixture Film %d", n), fmt.Sprintf("fixture film %d", n), n+1, 50+n)
			for person := range int64(6) {
				kind := []string{"cast", "cast", "cast", "cast", "director", "writer"}[person]
				exec(`INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord) VALUES(?,?,?,'Role',?,?)`, key, 700+person, fmt.Sprintf("Somebody %d", person), kind, person)
			}
		}
		for person := range 6 {
			imdb := ""
			if numbers {
				imdb = fmt.Sprintf("nm00%05d", person)
			}
			exec(`INSERT INTO catalog_people(person_tmdb,imdb) VALUES(?,?) ON CONFLICT(person_tmdb) DO UPDATE SET imdb=excluded.imdb`, 700+person, imdb)
		}
		if err := a.catalog.PrepareSearch(ctx); err != nil {
			t.Fatal(err)
		}
		instance, mounted := a.frontends.registry.Instance(core.Protocol("plex"))
		if !mounted {
			var err error
			if instance, err = a.frontends.registry.Mount(ctx, core.Protocol("plex")); err != nil {
				t.Fatal(err)
			}
		}
		var bodies []string
		for _, path := range paths {
			reqCtx, stats := store.WithQueryStats(ctx)
			stats.TrackAllStatements()
			r := httptest.NewRequest("GET", path, nil).WithContext(reqCtx)
			r.RemoteAddr = "192.0.2.20:1234"
			r.Header.Set("Accept", "application/json")
			r.Header.Set("X-Plex-Token", "owner-token")
			r.Header.Set("X-Plex-Client-Identifier", "people")
			w := httptest.NewRecorder()
			instance.Handler().ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body)
			}
			if !strings.Contains(w.Body.String(), "Fixture Film") {
				t.Errorf("%s shows no film: %.300s", path, w.Body)
			}
			// Episodes are read whole, for every app that asks for them later.
			if strings.Contains(path, "query=fixture") && !strings.HasPrefix(path, "/search") && !strings.Contains(path, ",tv") {
				for _, stmt := range stats.Statements() {
					if strings.Contains(stmt.SQL, "catalog_people ") {
						t.Errorf("%s looks up the numbers of people: %.200s", path, stmt.SQL)
					}
				}
				if !strings.Contains(w.Body.String(), "Somebody") {
					t.Errorf("%s shows nobody", path)
				}
			}
			// Each server has libraries of its own.
			bodies = append(bodies, uuids.ReplaceAllString(w.Body.String(), "uuid"))
		}
		film, err := a.catalog.Get(ctx, core.MovieKey(1))
		if err != nil || len(film.Cast) != 4 || (film.Cast[0].IMDB != "") != numbers {
			t.Errorf("the film itself: %+v, %v", film, err)
		}
		return bodies
	}
	with, without := answers(true), answers(false)
	for i, path := range paths {
		if with[i] != without[i] {
			at := 0
			for at < min(len(with[i]), len(without[i])) && with[i][at] == without[i][at] {
				at++
			}
			t.Errorf("%s differs at %d: %.160s\nand %.160s", path, at, with[i][max(0, at-60):], without[i][max(0, at-60):])
		}
	}
}
