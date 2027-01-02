package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// A film series has the films that the library's own list has, the oldest first: in the
// list of the series and in the row on a film's page, for each person, in each app. One
// film that isn't out at home, has no copy, no date or is above a person's limit is
// missing alone. It doesn't take the row with it.
func TestAFilmSeriesHasTheFilmsOfTheLibrary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		digital  bool
		upcoming bool
		owner    []string
	}{
		{"with a copy", false, false, []string{"First", "Second", "Third"}},
		{"with a copy, coming films shown", false, true, []string{"First", "Second", "Third", "Coming"}},
		{"out at home", true, false, []string{"First", "Second", "Third"}},
		{"out at home, coming films shown", true, true, []string{"First", "Second", "Third", "Coming"}},
	} {
		t.Run(tc.name, func(t *testing.T) { filmSeriesInEveryApp(t, tc.digital, tc.upcoming, tc.owner) })
	}
}

func filmSeriesInEveryApp(t *testing.T, digital, upcoming bool, owners []string) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }
	a := setupTestAppConfigured(t, true, Options{CatalogNow: clock, fixtureNow: clock}, func(cfg *config.Config) {
		mode := config.ModePlayable
		if digital {
			mode = config.ModeDigital
		}
		cfg.Availability.Mode, cfg.Availability.MovieMode = mode, mode
		cfg.Availability.ApplyMode()
		cfg.Availability.Monitor, cfg.Availability.Verify = false, false
		cfg.Availability.NewlyAvailable, cfg.Availability.PreferVerified = false, false
		cfg.Catalog.ShowUpcomingMovies = upcoming
		cfg.Indexers = []config.Indexer{{ID: "fixture-feed", Name: "Fixture", URL: "https://fixture.invalid", Enabled: true}}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	kidID, err := local.CreateViewer(ctx, "kid", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	kid, err := a.users.ActiveUser(ctx, kidID)
	if err != nil {
		t.Fatal(err)
	}
	kid.MaxContentRating = "PG"
	if err := a.users.UpdateUser(ctx, *kid); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	kidPlex, err := a.users.IssueDelegation(ctx, kid.ID)
	if err != nil {
		t.Fatal(err)
	}

	const series = 900
	year := func(y int) time.Time { return time.Date(y, 5, 1, 0, 0, 0, 0, time.UTC) }
	film := func(id int64, name, rating string, released time.Time) core.Title {
		return core.Title{Key: core.MovieKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeMovie, Title: name, ContentRating: rating, Released: released,
			HomeReleaseChecked: true, HomeReleased: released, CollectionID: series, CollectionName: "The Series", Rating: 8, VoteCount: 2000, Popularity: 50}
	}
	// Written out of order, and each hidden one stands between two that are shown.
	third, second, first := film(11, "Third", "PG", year(2010)), film(15, "Second", "R", year(2005)), film(13, "First", "PG", year(1999))
	noCopy, undated := film(12, "No copy", "PG", now.AddDate(0, 0, -40)), film(14, "Undated", "PG", time.Time{})
	cinema, coming := film(10, "In the cinema", "PG", now.AddDate(0, 0, -10)), film(16, "Coming", "PG", now.AddDate(0, 2, 0))
	undated.HomeReleased, cinema.HomeReleased, coming.HomeReleased = time.Time{}, time.Time{}, time.Time{}
	elsewhere := film(17, "Elsewhere", "PG", year(2001))
	elsewhere.CollectionID, elsewhere.CollectionName = 0, ""
	all := []core.Title{third, noCopy, second, undated, first, coming, cinema}
	for _, title := range append(slices.Clone(all), elsewhere) {
		if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	keys := make([]core.RatingKey, len(all))
	for i, title := range all {
		keys[i] = title.Key
	}
	members, _ := json.Marshal(keys)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_detail_lists(source,id,fetched_at,name,items) VALUES('collection',?,?,'The Series',?)`, series, now.Unix(), string(members)); err != nil {
		t.Fatal(err)
	}
	gate, err := a.availability.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []core.Title{first, second, third, elsewhere} {
		if _, err := a.db.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,first_playable_at,updated_at) VALUES(?,?,?,?)`, gate.GatePolicy, title.Key, now.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
		if err := a.catalog.RecordConsoleReleaseEvidence(ctx, title.Key, core.Release{ID: title.Key.String()}, "fixture-feed", gate.GatePolicy, now.Add(time.Hour).Unix(), 0, -1); err != nil {
			t.Fatal(err)
		}
	}
	a.availability.InvalidateTitleMatches()

	mount := func(protocol core.Protocol, adapter frontend.Frontend, viewer *core.User) (http.Handler, frontend.Experience) {
		t.Helper()
		exp, err := a.newSurfaceExperience(protocol)
		if err != nil {
			t.Fatal(err)
		}
		inst, err := adapter.Mount(ctx, frontend.Host{Sessions: frontendtest.Sessions{}, Experience: exp, Identity: frontendtest.Identity{
			ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
			ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
				return viewer, time.Time{}, nil
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		return inst.Handler(), exp
	}
	var profile string // Silo asks each request for the person's own number
	get := func(handler http.Handler, token, path string, out any) {
		t.Helper()
		request, answered := context.WithCancel(ctx)
		defer answered()
		r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(request)
		for name, value := range map[string]string{"Accept": "application/json", "X-Plex-Token": token, "X-Plex-Client-Identifier": "series", "Authorization": "Bearer fixture", "X-Emby-Token": "fixture",
			"X-Emby-Device-Id": "series", "X-Vela-Device-Id": "series", "X-Profile-Id": profile} {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(path, err)
		}
	}
	newestFirst := func(names []string) []string {
		names = slices.Clone(names)
		slices.Reverse(names)
		return names
	}
	for _, viewer := range []*core.User{owner, kid} {
		profile = strconv.FormatInt(viewer.ID, 10)
		want, token := owners, "test-owner"
		if viewer == kid {
			token = kidPlex
			want = slices.DeleteFunc(slices.Clone(owners), func(name string) bool { return name == second.Title })
		}
		same := func(where string, got []string, want []string) {
			t.Helper()
			if !slices.Equal(got, want) {
				t.Errorf("%s, %s: %q, want %q", where, viewer.Username, got, want)
			}
		}
		for _, app := range []struct {
			protocol core.Protocol
			adapter  frontend.Frontend
		}{
			{"jellyfin", mediabrowser.Jellyfin{MachineID: "series"}},
			{"emby", mediabrowser.Emby{MachineID: "series"}},
		} {
			handler, exp := mount(app.protocol, app.adapter, viewer)
			list := func(query string) (names []string, total int) {
				t.Helper()
				var body struct {
					Items            []struct{ Name string }
					TotalRecordCount int
				}
				get(handler, "", "/Items?"+query, &body)
				for _, item := range body.Items {
					names = append(names, item.Name)
				}
				return names, body.TotalRecordCount
			}
			where := string(app.protocol)
			library, _ := list("Recursive=true&IncludeItemTypes=Movie&SortBy=PremiereDate&Limit=50")
			same(where+", the library's own list", slices.DeleteFunc(library, func(name string) bool { return name == elsewhere.Title }), want)
			inside := "ParentId=" + ids.RatingKeyGUID(core.CollectionKey(series))
			names, total := list(inside)
			same(where+", the series", names, want)
			if total != len(want) {
				t.Errorf("%s, %s: the series tells %d films, want %d", where, viewer.Username, total, len(want))
			}
			var paged []string
			for start := 0; start < len(want)+1; start++ {
				page, total := list(fmt.Sprintf("%s&StartIndex=%d&Limit=1", inside, start))
				if total != len(want) {
					t.Errorf("%s, %s: the page from %d tells %d films, want %d", where, viewer.Username, start, total, len(want))
				}
				paged = append(paged, page...)
			}
			same(where+", the series page by page", paged, want)
			names, _ = list(inside + "&SortBy=DisplayOrder") // an order that Ether doesn't know
			same(where+", the series in an unknown order", names, want)
			names, _ = list(inside + "&SortBy=PremiereDate&SortOrder=Descending")
			same(where+", the series newest first", names, newestFirst(want))
			var boxes struct {
				Items []struct {
					Name       string
					ChildCount int
				}
			}
			get(handler, "", "/Items/"+ids.RatingKeyGUID(third.Key)+"/Collections", &boxes)
			if len(boxes.Items) != 1 || boxes.Items[0].Name != "The Series" || boxes.Items[0].ChildCount != len(want) {
				t.Errorf("%s, %s: the series on the film's page: %+v, want %d films", where, viewer.Username, boxes.Items, len(want))
			}
			// What is shown opens, and nothing else does.
			for _, title := range all {
				_, err := exp.Item(ctx, frontend.ItemRequest{Viewer: viewer, Key: title.Key})
				if shown := slices.Contains(want, title.Title); shown && err != nil {
					t.Errorf("%s, %s: %s is shown and doesn't open: %v", where, viewer.Username, title.Title, err)
				}
			}
		}
		siloApp, _ := mount("silo", silo.Frontend{MachineID: "series"}, viewer)
		var page struct {
			Total int
			Items []struct{ Title string }
		}
		get(siloApp, "", "/api/v2/library/1/collections/"+ids.RatingKeyGUID(core.CollectionKey(series))+"/items", &page)
		var shown []string
		for _, item := range page.Items {
			shown = append(shown, item.Title)
		}
		same("silo, the series", shown, want)

		velaRow := func() (names []string) {
			t.Helper()
			velaApp, _ := mount("vela", vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)}, viewer)
			var rows struct {
				Items []struct {
					CollectionID string
					Items        []struct{ Title struct{ Name string } }
				}
			}
			get(velaApp, "", "/vela/v0/rows?placement=detail&titleId="+ids.RatingKeyGUID(third.Key), &rows)
			for _, row := range rows.Items {
				if row.CollectionID == ids.RatingKeyGUID(core.CollectionKey(series)) {
					for _, item := range row.Items {
						names = append(names, item.Title.Name)
					}
				}
			}
			return names
		}
		others := slices.DeleteFunc(slices.Clone(want), func(name string) bool { return name == third.Title })
		same("vela, the row on a film's page", velaRow(), others) // Vela leaves the opened film out
		// Plex shows coming films nowhere, whatever the setting is.
		want = slices.DeleteFunc(slices.Clone(want), func(name string) bool { return name == coming.Title })
		for _, count := range []int{0, 2} {
			var hubs struct {
				MediaContainer struct {
					Hub []struct {
						HubIdentifier string
						Size          int
						More          bool
						Metadata      []struct{ Title string }
					}
				}
			}
			path, shown := "/hubs/metadata/"+third.Key.String()+"/related", want
			if count > 0 {
				path, shown = fmt.Sprint(path, "?count=", count), want[:min(2, len(want))]
			}
			get(a.Handler(), token, path, &hubs)
			var names []string
			for _, hub := range hubs.MediaContainer.Hub {
				if hub.HubIdentifier != "movie.collection" {
					continue
				}
				for _, item := range hub.Metadata {
					names = append(names, item.Title)
				}
				if hub.Size != len(hub.Metadata) || hub.More != (len(want) > len(shown)) {
					t.Errorf("plex, %s: the row tells %d films and more %t, and has %d", viewer.Username, hub.Size, hub.More, len(hub.Metadata))
				}
			}
			same(fmt.Sprintf("plex, the row on a film's page, count %d", count), names, shown)
		}
		var children struct {
			MediaContainer struct {
				Size     int
				Metadata []struct{ Title string }
			}
		}
		get(a.Handler(), token, "/library/sections/1/all?type=1&sort=originallyAvailableAt:asc", &children)
		var names []string
		for _, item := range children.MediaContainer.Metadata {
			if item.Title != elsewhere.Title {
				names = append(names, item.Title)
			}
		}
		same("plex, the library's own list", names, want)
		children.MediaContainer.Metadata = nil
		get(a.Handler(), token, "/library/collections/"+core.CollectionKey(series).String()+"/children", &children)
		names = nil
		for _, item := range children.MediaContainer.Metadata {
			names = append(names, item.Title)
		}
		same("plex, the series", names, want)

		// TMDB's series names a film whose own entry doesn't name the series.
		if _, err := a.db.ExecContext(ctx, "UPDATE catalog_titles SET collection_id=0 WHERE key=?", first.Key); err != nil {
			t.Fatal(err)
		}
		same("vela, the row with a film that only the series names", velaRow(), others)
		if _, err := a.db.ExecContext(ctx, "UPDATE catalog_titles SET collection_id=? WHERE key=?", series, first.Key); err != nil {
			t.Fatal(err)
		}
	}
}
