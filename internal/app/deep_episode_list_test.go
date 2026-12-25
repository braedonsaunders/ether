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
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// Scrolled past ten thousand episodes, a list over all libraries was empty by
// date added, by rating, year and length, and by anything with a second
// library of series.
func TestJellyfinEpisodesOfAllLibrariesFarDown(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppConfigured(t, true, Options{}, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{"jellyfin": {Enabled: true, Settings: map[string]any{"discovery": false}}}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const shows, perShow = 21, 490
	const total = shows * perShow
	first := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	for n := range shows {
		id := int64(3000 + n)
		if err := a.catalog.UpsertTitle(ctx, core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: fmt.Sprintf("Series %02d", n), Released: first}, true); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for n := range shows {
		id := int64(3000 + n)
		for e := range perShow {
			i := e*shows + n
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,show_key,season,episode,browsable,adult,released_ts,rating,year,runtime_sec)
				VALUES(?,'episode',?,?,?,?,1,?,1,0,?,?,?,?)`, core.EpisodeKey(id, 1, e+1), int64(9_000_000+i), fmt.Sprintf("Episode %05d", i), fmt.Sprintf("episode %05d", i),
				core.ShowKey(id), e+1, first.Unix()+int64(i)*3600, 1+float64(i)/2000, 1900+i%100, 60+i); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := a.frontends.registry.Mount(ctx, "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, "jellyfin")
	token, err := grants.Issue(ctx, owner.ID, nil, "jellyfin", core.Device{ID: "deep"})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(t *testing.T, query string) (int, []core.RatingKey) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Episode&SortOrder=Descending"+query, nil)
		req.Header.Set("Authorization", `MediaBrowser Client="TV", DeviceId="deep", Token="`+token+`"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		var got struct {
			TotalRecordCount int
			Items            []struct{ ID string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %v %s", query, w.Code, err, w.Body)
		}
		var keys []core.RatingKey
		for _, item := range got.Items {
			key, err := ids.ParseRatingKeyGUID(item.ID)
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key)
		}
		return got.TotalRecordCount, keys
	}
	check := func(t *testing.T, sorts ...string) {
		for _, sort := range sorts {
			for _, start := range []int{9_990, 10_001, total - 5, total + 100} {
				count, keys := ask(t, fmt.Sprintf("&SortBy=%s&StartIndex=%d&Limit=10", sort, start))
				want := max(0, min(10, total-start))
				if len(keys) != want || want > 0 && count < start+want {
					t.Errorf("%s from %d: %d episodes of %d, want %d", sort, start, len(keys), count, want)
					continue
				}
				if sort == "ProductionYear" {
					continue // Many share a year.
				}
				for n, key := range keys {
					if i := total - 1 - start - n; key != core.EpisodeKey(int64(3000+i%shows), 1, i/shows+1) {
						t.Errorf("%s: number %d is %d, want episode %d", sort, start+n, key, i)
					}
				}
			}
		}
	}
	t.Run("one library", func(t *testing.T) {
		check(t, "DateCreated", "CommunityRating", "Runtime", "ProductionYear", "PremiereDate", "SortName")
	})
	alone, _ := ask(t, "&Limit=0")
	member := core.LibraryExclusion{Name: "Some series", MediaType: "show", Action: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: "title", Op: "is", Value: json.RawMessage(fmt.Sprintf("%q", core.ShowKey(3001).String()))}}}
	if _, err := a.libraries.Create(ctx, "Some Series", core.TypeShow, []core.LibraryExclusion{member}, "hide", core.Presentations{MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "tvshows"}}); err != nil {
		t.Fatal(err)
	}
	t.Run("two libraries", func(t *testing.T) {
		if count, _ := ask(t, "&Limit=0"); count <= alone {
			t.Fatalf("%d episodes, the second library isn't there", count)
		}
		check(t, "DateCreated", "SortName", "ProductionYear")
	})
}
