package app

import (
	"encoding/json"
	"fmt"
	"io"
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

// A share with labels or ratings of its own has no kept total, and a page counts
// little further than its own end. An app that trusts the first page's total must find
// every title all the same: the total is what the pages hold together.
func TestLibraryTotalOfAShareIsWhatItsPagesHold(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{CatalogNow: perfGateNow, fixtureNow: perfGateNow, fixtureDisablePluginScheduler: true,
		plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}}, func(c *config.Config) {
		own := map[string]any{"port": float64(0), "discovery": false}
		c.Frontends = map[string]config.Frontend{"jellyfin": {Enabled: true, Settings: own}, "emby": {Enabled: true, Settings: own}}
	})
	released := perfGateNow().AddDate(-3, 0, 0)
	film := func(n int64, rating string) core.Title {
		return core.Title{Key: core.MovieKey(n), IDs: core.IDs{TMDB: n}, Type: core.TypeMovie, Title: fmt.Sprintf("Film %05d", n), ContentRating: rating, Popularity: 5, Released: released}
	}
	put := func(title core.Title) {
		t.Helper()
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	const count = 1700
	var labelled, hidden []core.RatingKey
	for n := int64(1); n <= count; n++ {
		put(film(n, []string{"PG", "PG-13", "G", "PG", "G", "PG", "R"}[n%7]))
		put(core.Title{Key: core.ShowKey(n), IDs: core.IDs{TMDB: n}, Type: core.TypeShow, Title: fmt.Sprintf("Series %05d", n), ContentRating: []string{"TV-PG", "TV-14", "TV-G", "TV-PG", "TV-MA"}[n%5],
			Popularity: 5, Released: released, LastAirDate: released, LeafCount: 1})
		if n%10 != 0 {
			labelled = append(labelled, core.MovieKey(n))
		} else {
			hidden = append(hidden, core.ShowKey(n))
		}
	}
	tag := func(keys []core.RatingKey, name string) {
		t.Helper()
		for len(keys) > 0 {
			part := keys[:min(len(keys), 200)]
			keys = keys[len(part):]
			if tags, err := a.catalog.BulkTags(ctx, part, []string{name}, nil); err != nil || len(tags.Skipped) != 0 {
				t.Fatalf("tag: %+v, %v", tags, err)
			}
		}
	}
	tag(labelled, "Shared")
	tag(hidden, "Hidden")
	share := func(labels, ratings plextv.ShareDefaults) {
		t.Helper()
		if err := a.users.SyncFriends(ctx, []plextv.Friend{
			{PlexID: 811, Username: "labels", Token: "labels-plex", AllLibs: true, Share: labels},
			{PlexID: 812, Username: "ratings", Token: "ratings-plex", AllLibs: true, Share: ratings},
		}); err != nil {
			t.Fatal(err)
		}
	}
	byLabel := plextv.ShareDefaults{FilterMovies: "contentRating!=R|label=Shared", FilterTelevision: "contentRating!=TV-MA|label!=Hidden", HasSettings: true}
	byRating := plextv.ShareDefaults{FilterMovies: "contentRating!=R", FilterTelevision: "contentRating!=TV-MA", HasSettings: true}
	share(byLabel, byRating)

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	type page struct {
		Items            []struct{ ID string }
		TotalRecordCount int
	}
	tokens := map[string]string{}
	read := func(app string, viewer int64, query string) (out page) {
		t.Helper()
		device := core.Device{ID: "tv-" + app}
		name := fmt.Sprint(app, viewer)
		if tokens[name] == "" {
			if tokens[name], err = grants.Issue(ctx, viewer, nil, app, device); err != nil {
				t.Fatal(err)
			}
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/"+app+"/Items?"+query, nil)
		req.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="Web", Device="Browser", DeviceId=%q, Version="10.9.0", Token=%q`, device.ID, tokens[name]))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || json.Unmarshal(body, &out) != nil {
			t.Fatalf("%s %s: HTTP %d %.300s", app, query, res.StatusCode, body)
		}
		return out
	}
	labels, ratings := a.users.ActivePlexUserByPlexID(811).ID, a.users.ActivePlexUserByPlexID(812).ID
	check := func(what string) (totals map[string]int) {
		t.Helper()
		totals = map[string]int{}
		for _, app := range []string{"jellyfin", "emby"} {
			for _, viewer := range []int64{labels, ratings} {
				for library, kind := range map[int64]string{1: "Movie", 2: "Series"} {
					folder, err := ids.GUID(ids.View, library)
					if err != nil {
						t.Fatal(err)
					}
					query := "Recursive=true&SortBy=SortName&SortOrder=Ascending&ParentId=" + folder + "&IncludeItemTypes=" + kind
					// The count can go on behind a first page that comes too soon for it.
					read(app, viewer, query+"&Limit=100")
					if !a.quiesce(ctx, 5*time.Minute) {
						t.Fatal("the counts behind the pages never ended")
					}
					first := read(app, viewer, query+"&Limit=100").TotalRecordCount
					// Just after a change it can be the number from before, until the
					// count behind that page is done.
					held := 0
					for {
						page := read(app, viewer, fmt.Sprintf("%s&Limit=400&StartIndex=%d&EnableTotalRecordCount=false", query, held))
						if held += len(page.Items); len(page.Items) == 0 {
							break
						}
					}
					for begun := time.Now(); first != held && time.Since(begun) < 5*time.Minute; time.Sleep(100 * time.Millisecond) {
						first = read(app, viewer, query+"&Limit=100").TotalRecordCount
					}
					found := map[string]bool{}
					for {
						next := read(app, viewer, fmt.Sprintf("%s&Limit=400&StartIndex=%d", query, len(found)))
						if next.TotalRecordCount != first {
							t.Errorf("%s, %s viewer %d %s: from %d on the total is %d, on the first page %d", what, app, viewer, kind, len(found), next.TotalRecordCount, first)
						}
						before := len(found)
						for _, item := range next.Items {
							found[item.ID] = true
						}
						if len(found) == before {
							break
						}
					}
					if first != len(found) || first < 1100 {
						t.Errorf("%s, %s viewer %d %s: the first page says %d, the pages hold %d", what, app, viewer, kind, first, len(found))
					}
					if zero := read(app, viewer, query+"&Limit=0").TotalRecordCount; zero != first {
						t.Errorf("%s, %s viewer %d %s: asked for the number only it is %d, want %d", what, app, viewer, kind, zero, first)
					}
					name := fmt.Sprint(viewer, kind)
					if totals[name] != 0 && totals[name] != first {
						t.Errorf("%s, viewer %d %s: %d in one app and %d in the other", what, viewer, kind, totals[name], first)
					}
					totals[name] = first
				}
			}
		}
		return totals
	}
	films := func(totals map[string]int, viewer int64) int { return totals[fmt.Sprint(viewer, "Movie")] }

	at := check("at first")
	if films(at, labels) >= films(at, ratings) {
		t.Fatalf("both shares have the same films: %v", at)
	}
	put(film(count+1, "PG"))
	tag([]core.RatingKey{core.MovieKey(count + 1)}, "Shared")
	added := check("after a new film")
	if films(added, labels) != films(at, labels)+1 || films(added, ratings) != films(at, ratings)+1 {
		t.Errorf("a new film: %v, before %v", added, at)
	}
	put(film(1, "R"))
	less := check("after a film went above the limit")
	if films(less, labels) != films(at, labels) || films(less, ratings) != films(at, ratings) {
		t.Errorf("one film less: %v, before %v", less, added)
	}
	// The owner takes the labels off the first share. No title changes with it.
	share(byRating, byRating)
	if same := check("after the share changed"); films(same, labels) != films(same, ratings) {
		t.Errorf("the same share has other films: %v", same)
	}
}
