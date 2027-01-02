package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/personalize"
)

// One stored channel can't be unpacked, and with it none of Live TV can be read. Nobody
// waits for that: the first Home there ever was goes out with its other rows and says that
// it isn't whole, and so does the next one. Once the channel is repaired, its row is there.
func TestFirstHomeWithALiveTVThatCannotBeRead(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	start := func(t *testing.T) *App {
		a := setupTestAppIn(t, dir, true, Options{plextvHTTP: &http.Client{Transport: perfMatrixPlexTV{}}}, func(c *config.Config) {
			c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}}
		})
		// Plex shows Live TV only to an owner with a Plex Pass.
		if err := a.cfg.Update(func(c *config.Config) error {
			c.Plex.Token, c.Plex.Claimed = "fixture-plex-owner", true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := a.registrar.RefreshOwner(ctx); err != nil {
			t.Fatal(err)
		}
		return a
	}
	set := func(t *testing.T, a *App, number string) {
		t.Helper()
		if _, err := a.db.ExecContext(ctx, `UPDATE livetv_channels SET data=json_set(data,'$.number',json(?))`, number); err != nil {
			t.Fatal(err)
		}
	}
	var owner perfharness.Viewer
	t.Run("before", func(t *testing.T) {
		a := start(t)
		var keys []string
		for n := range int64(8) {
			title := core.Title{Key: core.MovieKey(9000 + n), IDs: core.IDs{TMDB: 9000 + n}, Type: core.TypeMovie, Title: "Film", ContentRating: "G", Popularity: 9, VoteCount: 500, Rating: 7, Released: time.Now().AddDate(-2, 0, 0)}
			if err := a.catalog.UpsertDetailedTitle(ctx, title); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, title.Key.String())
		}
		viewers, err := perfharness.MintCredentials(ctx, a.db, 1)
		if err == nil {
			err = a.users.RefreshViewers(ctx)
		}
		if err != nil || len(viewers) != 1 {
			t.Fatalf("%d viewers, %v", len(viewers), err)
		}
		owner = viewers[0]
		if _, err := a.livetv.SaveChannel(ctx, livetv.Channel{Name: "Own", Number: "7", Kind: "virtual", Enabled: true, Items: []livetv.Item{{Key: core.MovieKey(9000), Title: "Film", DurationMS: 7200000}}}); err != nil {
			t.Fatal(err)
		}
		// The owner has put "On Now" on Home, beside a row of films.
		films, err := a.collections.CreateSpec(ctx, core.CollectionSpec{Name: "Films", MediaType: "movie", Sources: []core.CollectionSource{{Kind: "titles", Keys: keys}}})
		if err != nil {
			t.Fatal(err)
		}
		row := func(id, kind string, params map[string]string) core.Row {
			return core.Row{ID: id, Source: core.RowSource{Kind: kind, Params: params}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}}}
		}
		if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{row("raaaaaaaa", "collection", map[string]string{"collection": films.ID}), row("rbbbbbbbb", personalize.KindLive, nil)}}); err != nil {
			t.Fatal(err)
		}
		set(t, a, "7") // a number where a text belongs
	})
	open := func(t *testing.T, a *App) (rows []string, unfinished bool, waits int) {
		t.Helper()
		inst, mounted := a.frontends.registry.Instance("plex")
		if !mounted {
			t.Fatal("Plex isn't mounted")
		}
		request, cancel := context.WithTimeout(frontend.WithWaitingCount(ctx, func() func() { waits++; return func() {} }), 15*time.Second)
		defer cancel()
		r := httptest.NewRequest(http.MethodGet, "/hubs/promoted?count=20", nil).WithContext(request)
		for k, v := range map[string]string{"X-Plex-Token": owner.PlexToken, "X-Plex-Client-Identifier": "tv", "X-Plex-Product": "Plex Web", "X-Plex-Platform": "Chrome", "Accept": "application/json"} {
			r.Header.Set(k, v)
		}
		w, begun := httptest.NewRecorder(), time.Now()
		inst.Handler().ServeHTTP(w, r)
		var page struct {
			MediaContainer struct {
				Hub []struct {
					HubIdentifier string `json:"hubIdentifier"`
				} `json:"Hub"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%d, %v", w.Code, err)
		}
		for _, row := range page.MediaContainer.Hub {
			rows = append(rows, row.HubIdentifier)
		}
		unfinished = w.Header().Get("X-Ether-Home-Partial") != ""
		t.Logf("rows %v, unfinished %t, waited %d times for late rows, %s", rows, unfinished, waits, time.Since(begun))
		return rows, unfinished, waits
	}
	t.Run("it cannot", func(t *testing.T) {
		a := start(t)
		for range 2 {
			if rows, unfinished, waits := open(t, a); len(rows) == 0 || slices.Contains(rows, "live") || !unfinished || waits > 0 {
				t.Errorf("rows %v, unfinished %t, waited %d times", rows, unfinished, waits)
			}
		}
		set(t, a, `"7"`)
	})
	t.Run("again it can", func(t *testing.T) {
		if rows, unfinished, _ := open(t, start(t)); !slices.Contains(rows, "live") || unfinished {
			t.Errorf("rows %v, unfinished %t", rows, unfinished)
		}
	})
}
