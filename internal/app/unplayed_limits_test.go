package app

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
)

// The numbers of unwatched episodes of a viewer with limits, asked of the running
// server with the owner's library rules beside the viewer's own.
func TestUnplayedCountsKeepTheServersRules(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppConfigured(t, true, Options{fixtureDisableAvailability: true}, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{"jellyfin": {Enabled: true}}
	})
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	hide := core.LibraryExclusion{Name: "No drama", MediaType: "show", Action: "hide", Match: "all",
		Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: json.RawMessage(`"Drama"`)}}}
	if err := a.libraries.SetRules(ctx, core.LibraryShows, []core.LibraryExclusion{hide}, "show"); err != nil {
		t.Fatal(err)
	}
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	kinds := []struct {
		genre, rating string
		episodes      []string
	}{
		{"Comedy", "TV-PG", []string{"", "", ""}},
		{"Comedy", "TV-PG", []string{"TV-PG", "TV-MA", "TV-G"}},
		{"Comedy", "TV-MA", []string{"", ""}},
		{"Drama", "TV-PG", []string{"", ""}},
		{"Comedy", "", []string{"", "18+"}},
	}
	var shows []core.RatingKey
	for i, kind := range kinds {
		id := int64(88_000 + i)
		show := core.ShowKey(id)
		shows = append(shows, show)
		titles := []core.Title{{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: fmt.Sprint("Series ", i), Genres: []string{kind.genre}, ContentRating: kind.rating, Released: released}}
		for n, rating := range kind.episodes {
			titles = append(titles, core.Title{Key: core.EpisodeKey(id, 1, n+1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: n + 1, Title: "Episode", ContentRating: rating, Released: released})
		}
		if err := a.catalog.UpsertDetailedTitles(ctx, titles); err != nil {
			t.Fatal(err)
		}
	}
	exp, err := a.newSurfaceExperience("jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	counter := exp.(interface {
		LocalUnplayedCounts(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]int, error)
		LocalEpisodes(ctx context.Context, viewer *core.Viewer, key core.RatingKey) ([]core.Title, bool, error)
	})
	for i, tc := range []struct{ cap, share string }{
		{"TV-PG", ""}, {"TV-MA", ""}, {"", "contentRating!=TV-MA%2CNC-17"}, {"TV-14", "label!=Hidden"},
	} {
		id, err := local.CreateViewer(ctx, fmt.Sprint("limited-", i), "password-1234")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.ExecContext(ctx, `UPDATE auth_users SET max_content_rating=? WHERE id=?`, tc.cap, id); err != nil {
			t.Fatal(err)
		}
		if tc.share != "" {
			if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_plex_defaults(user_id,plex_id,payload,updated_at) VALUES(?,?,?,?)`, id, 9100+id,
				fmt.Sprintf(`{"filterMovies":%q,"filterTelevision":%q,"hasSettings":true}`, tc.share, tc.share), time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
		}
		if err := a.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
		viewer, err := a.users.ActiveUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		got, err := counter.LocalUnplayedCounts(ctx, viewer, shows)
		if err != nil {
			t.Fatal(err)
		}
		some := false
		for n, show := range shows {
			episodes, _, err := counter.LocalEpisodes(ctx, viewer, show)
			if err != nil {
				t.Fatal(err)
			}
			number, shown := got[show]
			if number != len(episodes) || shown != (len(episodes) > 0) {
				t.Errorf("cap %q, share %q, series %d: %d unwatched (shown %t), the viewer sees %d episodes", tc.cap, tc.share, n, number, shown, len(episodes))
			}
			some = some || shown
		}
		if !some {
			t.Errorf("cap %q, share %q: no number at all", tc.cap, tc.share)
		}
	}
}
