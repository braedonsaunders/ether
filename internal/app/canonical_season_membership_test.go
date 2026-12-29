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

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMountedCanonicalSeasonMembershipKeepsContinueOnCurrentSeasons(t *testing.T) {
	if dsn, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, dsn)
	}
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const tmdbID = 34045
	show := core.ShowKey(tmdbID)
	// Saved 34045 snapshot: 18 regular headers, episodes under 19–21 with
	// no headers, and the parent TMDB ID on the tail of season 18 and on 21.
	// Earlier season details and uncaptured episode IDs are synthetic.
	counts := map[int]int{16: 29, 17: 19, 18: 18, 19: 29, 20: 18, 21: 2}
	latest := map[int]string{16: "2025-06-15", 17: "2026-02-01", 18: "2026-12-13",
		19: "2025-06-16", 20: "2026-02-08", 21: "2026-10-16"}
	premiere := time.Date(2010, 9, 26, 0, 0, 0, 0, time.UTC)
	titles := []core.Title{{Key: show, Type: core.TypeShow, Title: "Sister Wives", Released: premiere, ChildCount: 18, LeafCount: 278,
		IDs: core.IDs{TMDB: tmdbID, TVDB: 193711, IMDB: "tt1721666"}, Status: "Returning Series"}}
	var watchedSeason []core.RatingKey
	episodes := 0
	for season := 0; season <= 21; season++ {
		count, released := max(counts[season], 1), premiere
		if date := latest[season]; date != "" {
			released, err = time.Parse(time.DateOnly, date)
			if err != nil {
				t.Fatal(err)
			}
		}
		if season <= 18 {
			headerCount := count
			if season == 18 {
				headerCount = 11
			}
			titles = append(titles, core.Title{
				Key: core.SeasonKey(tmdbID, season), Type: core.TypeSeason, ShowKey: show,
				IDs: core.IDs{TMDB: int64(99000 + season)}, Season: season, ChildCount: headerCount, Released: released,
				Title: fmt.Sprintf("Season %d", season),
			})
		}
		episodes += count
		for number := 1; number <= count; number++ {
			key := core.EpisodeKey(tmdbID, season, number)
			episodeID := int64(8000000 + season*100 + number)
			air := released
			if season == 21 || season == 18 && number > 11 {
				episodeID = tmdbID
				if season == 18 {
					air = time.Date(2023, 11, 10, 1, 22, 16, 0, time.UTC)
				}
			}
			titles = append(titles, core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show,
				IDs: core.IDs{TMDB: episodeID}, Season: season, Episode: number, Released: air, Runtime: 45 * time.Minute,
				Title: fmt.Sprintf("S%02dE%02d", season, number)})
			if season == 18 {
				watchedSeason = append(watchedSeason, key)
			}
		}
	}
	if err := a.catalog.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}

	if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: []core.Row{
		{Source: core.RowSource{Kind: "continue-watching"}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
		{Source: core.RowSource{Kind: "up-next"}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := a.state.ScrobbleMany(ctx, viewer.ID, []core.RatingKey{core.EpisodeKey(tmdbID, 17, 19)}); err != nil {
		t.Fatal(err)
	}
	if err := a.personalize.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	const device = "season-membership"
	tokens := make(map[core.Protocol]string)
	for _, protocol := range []core.Protocol{"jellyfin", "vela"} {
		dev := core.Device{ID: device}
		token, err := grants.Issue(ctx, viewer.ID, nil, string(protocol), dev)
		if err != nil {
			t.Fatal(err)
		}
		if protocol == "vela" {
			if _, err := grants.IssueRefresh(ctx, "vela", token, dev); err != nil {
				t.Fatal(err)
			}
		}
		tokens[protocol] = token
	}
	handlers := make(map[core.Protocol]http.Handler)
	for _, protocol := range []core.Protocol{"plex", "jellyfin", "vela"} {
		inst, mounted := a.frontends.registry.Instance(protocol)
		if !mounted {
			inst, err = a.frontends.registry.Mount(ctx, protocol)
			if err != nil {
				t.Fatal(err)
			}
		}
		handlers[protocol] = inst.Handler()
	}

	authorize := func(protocol core.Protocol, req *http.Request) {
		switch protocol {
		case "plex":
			req.Header.Set("Accept", "application/json")
			req.Header.Set("X-Plex-Token", "test-owner")
			req.Header.Set("X-Plex-Client-Identifier", device)
			req.Header.Set("X-Plex-Product", "Plex for Apple TV")
			req.Header.Set("X-Plex-Platform", "tvOS")
		case "jellyfin":
			req.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Web", DeviceId="`+device+`", Token="`+tokens[protocol]+`"`)
		case "vela":
			req.Header.Set("Authorization", "Bearer "+tokens[protocol])
			req.Header.Set("X-Vela-Device-Id", device)
		}
	}
	get := func(protocol core.Protocol, path string, body any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		authorize(protocol, req)
		out := httptest.NewRecorder()
		handlers[protocol].ServeHTTP(out, req)
		if out.Code != http.StatusOK {
			t.Fatalf("%s %s = %d: %s", protocol, path, out.Code, out.Body)
		}
		if err := json.Unmarshal(out.Body.Bytes(), body); err != nil {
			t.Fatalf("%s %s: %v", protocol, path, err)
		}
	}
	type item struct {
		ID, RatingKey string
		Title         json.RawMessage
	}
	type response struct {
		Items          []item
		MediaContainer struct {
			Metadata []item
		}
	}
	assertItems := func(protocol core.Protocol, path string, want []core.RatingKey) {
		t.Helper()
		var doc response
		get(protocol, path, &doc)
		items := append(doc.Items, doc.MediaContainer.Metadata...)
		got := make([]string, 0, len(items))
		for _, item := range items {
			key := item.ID
			if protocol == "plex" {
				key = item.RatingKey
			} else if protocol == "vela" && key == "" && len(item.Title) > 0 {
				var title struct{ ID string }
				if err := json.Unmarshal(item.Title, &title); err != nil {
					t.Fatalf("%s %s title: %v", protocol, path, err)
				}
				key = title.ID
			}
			got = append(got, key)
		}
		wantWire := make([]string, 0, len(want))
		for _, key := range want {
			if protocol == "plex" {
				wantWire = append(wantWire, key.String())
			} else {
				wantWire = append(wantWire, ids.RatingKeyGUID(key))
			}
		}
		slices.Sort(got)
		slices.Sort(wantWire)
		if !slices.Equal(got, wantWire) {
			t.Fatalf("%s %s = %v, want %v", protocol, path, got, wantWire)
		}
	}
	seasonKeys := make([]core.RatingKey, 0, 19)
	for season := 0; season <= 18; season++ {
		seasonKeys = append(seasonKeys, core.SeasonKey(tmdbID, season))
	}
	season := core.SeasonKey(tmdbID, 18)
	guid := ids.RatingKeyGUID(show)
	assertItems("plex", "/library/metadata/"+show.String()+"/children", seasonKeys)
	assertItems("jellyfin", "/Shows/"+guid+"/Seasons", seasonKeys)
	assertItems("vela", "/vela/v0/titles/"+guid+"/children", seasonKeys)
	assertItems("plex", "/library/metadata/"+season.String()+"/children", watchedSeason)
	assertItems("jellyfin", "/Shows/"+guid+"/Episodes?SeasonId="+ids.RatingKeyGUID(season), watchedSeason)
	assertItems("vela", "/vela/v0/titles/"+ids.RatingKeyGUID(season)+"/children", watchedSeason)

	// The old seasons aren't listed, but whoever comes from one of their episodes gets there.
	joined := core.SeasonKey(tmdbID, 19)
	var joinedEpisodes []core.RatingKey
	for number := 1; number <= counts[19]; number++ {
		joinedEpisodes = append(joinedEpisodes, core.EpisodeKey(tmdbID, 19, number))
	}
	assertItems("plex", "/library/metadata/"+joined.String(), []core.RatingKey{joined})
	assertItems("plex", "/library/metadata/"+joined.String()+"/children", joinedEpisodes)
	assertItems("jellyfin", "/Shows/"+guid+"/Episodes?SeasonId="+ids.RatingKeyGUID(joined), joinedEpisodes)
	assertItems("vela", "/vela/v0/titles/"+ids.RatingKeyGUID(joined)+"/children", joinedEpisodes)
	for protocol, path := range map[core.Protocol]string{"jellyfin": "/Items/", "vela": "/vela/v0/titles/"} {
		var opened any
		get(protocol, path+ids.RatingKeyGUID(joined), &opened)
	}

	readContinue := func(want []core.RatingKey) {
		t.Helper()
		assertItems("plex", "/hubs/continueWatching/items?count=20", want)
		assertItems("jellyfin", "/Shows/NextUp?Limit=20", want)
		var rows struct {
			Items []struct {
				Purpose core.RowPurpose
				Items   []item
			}
		}
		get("vela", "/vela/v0/rows", &rows)
		var got, wantIDs []string
		for _, row := range rows.Items {
			if row.Purpose == frontend.RowContinue {
				for _, item := range row.Items {
					got = append(got, item.ID)
				}
			}
		}
		for _, key := range want {
			wantIDs = append(wantIDs, ids.RatingKeyGUID(key))
		}
		if !slices.Equal(got, wantIDs) {
			t.Fatalf("Vela Continue Watching = %v, want %v", got, wantIDs)
		}
	}
	next := []core.RatingKey{core.EpisodeKey(tmdbID, 18, 1)}
	readContinue(next)
	readContinue(next)
	if err := a.state.ScrobbleMany(ctx, viewer.ID, watchedSeason); err != nil {
		t.Fatal(err)
	}
	// The series goes on with the next stored episode.
	next = []core.RatingKey{core.EpisodeKey(tmdbID, 19, 1)}
	readContinue(next)
	readContinue(next)

	// A mark on the whole series is for the old seasons, too, and so is taking it back.
	// Otherwise the next one would be offered for good.
	for _, mark := range []struct {
		protocol                     core.Protocol
		method, path, body           string
		undoMethod, undoPath, unbody string
	}{
		{"plex", "GET", "/:/scrobble?identifier=com.plexapp.plugins.library&key=" + show.String(), "",
			"GET", "/:/unscrobble?identifier=com.plexapp.plugins.library&key=" + show.String(), ""},
		{"jellyfin", "POST", "/UserPlayedItems/" + guid, "", "DELETE", "/UserPlayedItems/" + guid, ""},
		{"vela", "POST", "/vela/v0/titles/" + guid + "/watch", `{"played":true}`, "POST", "/vela/v0/titles/" + guid + "/watch", `{"played":false}`},
	} {
		send := func(method, path, body string) {
			t.Helper()
			req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
			authorize(mark.protocol, req)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", method+path+body)
			out := httptest.NewRecorder()
			handlers[mark.protocol].ServeHTTP(out, req)
			if out.Code >= 300 {
				t.Fatalf("%s %s = %d: %s", method, path, out.Code, out.Body)
			}
		}
		watched := func(want int) {
			t.Helper()
			var got int
			if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_watch WHERE user_id=? AND view_count>0`, viewer.ID).Scan(&got); err != nil || got != want {
				t.Fatalf("%s: %d episodes are watched, want %d (%v)", mark.protocol, got, want, err)
			}
		}
		send(mark.method, mark.path, mark.body)
		watched(episodes)
		readContinue(nil)
		send(mark.undoMethod, mark.undoPath, mark.unbody)
		watched(0)
		if err := a.state.ScrobbleMany(ctx, viewer.ID, watchedSeason); err != nil {
			t.Fatal(err)
		}
		readContinue(next)
	}
}
