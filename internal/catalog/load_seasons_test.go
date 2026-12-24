package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// longShow answers as TMDB and as TVDB for a show of many seasons of two
// episodes each, and notes what it was asked.
type longShow struct {
	TMDB
	status   string
	specials bool        // TMDB has a season 0
	counts   map[int]int // episodes that are counted and not two; none of them is listed beyond two
	mu       sync.Mutex
	asked    []string
	failing  map[int]error
}

const longSeasons = 40

func (f *longShow) ask(what string, season int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, fmt.Sprintf("%s %d", what, season))
	return f.failing[season]
}

// took is what was asked since the last call, in order.
func (f *longShow) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.asked
	f.asked = nil
	slices.Sort(out)
	return out
}

func (f *longShow) count(season int) int {
	if n, ok := f.counts[season]; ok {
		return n
	}
	return 2
}

func longAired(season, episode int) time.Time {
	return metadataDate("1980-01-01").AddDate(season, 0, 7*episode)
}

func (f *longShow) TVDetails(_ context.Context, id int64) (*tmdb.TVDetails, error) {
	d := &tmdb.TVDetails{TVShow: tmdb.TVShow{ID: id, Name: "Harbour Lane", FirstAirDate: "1981-01-08"}, Status: f.status, LastAirDate: "2020-01-15", NumberOfSeasons: longSeasons}
	for n := 0; n <= longSeasons; n++ {
		if n > 0 || f.specials {
			d.Seasons = append(d.Seasons, tmdb.SeasonSummary{ID: int64(n + 1), SeasonNumber: n, EpisodeCount: f.count(n), AirDate: longAired(n, 1).Format(time.DateOnly)})
		}
	}
	return d, f.ask("show", -1)
}

func (f *longShow) SeasonDetails(_ context.Context, _ int64, season int) (*tmdb.SeasonDetails, error) {
	d := &tmdb.SeasonDetails{ID: int64(season + 1), SeasonNumber: season}
	for n := 1; n <= min(f.count(season), 2); n++ {
		d.Episodes = append(d.Episodes, tmdb.Episode{ID: int64(1000*(season+1) + n), SeasonNumber: season, EpisodeNumber: n, Name: "Stored", AirDate: longAired(season, n).Format(time.DateOnly)})
	}
	return d, f.ask("season", season)
}

type longTVDB struct {
	layoutSource
	*longShow
}

func (f longTVDB) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) (out []core.SeasonSummary, _ error) {
	for n := 1; n <= longSeasons; n++ {
		out = append(out, core.SeasonSummary{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(500 + n), Type: core.TypeSeason}, Season: n, Title: "Season", EpisodeCount: f.count(n), AirDate: longAired(n, 1).Format(time.DateOnly)})
	}
	return out, f.ask("order", -1)
}

func (f longTVDB) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) (out []core.EpisodeDetail, _ error) {
	for n := 1; n <= min(f.count(season), 2); n++ {
		id := int64(100*season + n)
		out = append(out, core.EpisodeDetail{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(id), Type: core.TypeEpisode}, IDs: core.IDs{TVDB: id},
			Season: season, Episode: n, Title: "Stored", AirDate: longAired(season, n).Format(time.DateOnly)})
	}
	return out, f.ask("order season", season)
}

// longCatalog has the show in an order, with nothing of it opened. How TheTVDB
// numbers it is known already: a season that is loaded has that asked for once,
// beside it.
func longCatalog(t *testing.T, db *sql.DB, f *longShow, order core.EpisodeOrder, now func() time.Time) *Catalog {
	t.Helper()
	c, err := New(db, f, config.Catalog{}, slog.New(slog.DiscardHandler), WithNow(now))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.MetadataSources().Register(longTVDB{longShow: f})
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: order, LibraryID: 2}, nil
	})
	if err := c.UpsertTitle(t.Context(), core.Title{Key: core.ShowKey(70), Type: core.TypeShow, IDs: core.IDs{TMDB: 70, TVDB: 9070}, Title: "Harbour Lane", Status: f.status}, true); err != nil {
		t.Fatal(err)
	}
	walk, err := json.Marshal(releaseCrosswalk{Version: releaseCrosswalkVersion})
	if err == nil {
		_, err = db.ExecContext(t.Context(), `INSERT INTO catalog_release_crosswalk(show_key,provider,order_kind,fetched_at,payload) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`,
			core.ShowKey(70), order.Source, order.Kind, now().Unix(), string(walk))
	}
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A show nobody ever opened is there after one refresh and one load, with one
// request for its list of seasons and one for each season. After that nothing is
// asked: also not for a season that was only announced or has fewer episodes than
// the show's details count, nor by a server that starts anew.
func TestLoadSeasonsNeverOpened(t *testing.T) {
	aired := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	for _, tc := range []struct {
		name     string
		order    core.EpisodeOrder
		status   string
		specials bool
		want     int
		first    int // that the refresh loads already
	}{
		{"TMDB, returning", tmdbAired, "Returning Series", false, 41, 1},
		{"TMDB, ended for long", tmdbAired, "Ended", false, 41, 0},
		{"TMDB, with specials", tmdbAired, "Ended", true, 42, 0},
		{"TVDB", aired, "Returning Series", false, 41, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, show := t.Context(), core.ShowKey(70)
			f := &longShow{status: tc.status, specials: tc.specials, counts: map[int]int{7: 9, 8: 0}}
			db := store.OpenTest(t)
			c := longCatalog(t, db, f, tc.order, time.Now)
			var all []int
			for n := range longSeasons + 1 {
				all = append(all, n)
			}
			load := func(c *Catalog, want int) {
				t.Helper()
				if _, err := c.RefreshSchedule(ctx, show); err != nil {
					t.Fatal(err)
				}
				if n, err := c.LoadSeasons(ctx, show, append(slices.Clone(all), 77)); err != nil || n != want {
					t.Fatalf("loaded %d, want %d: %v", n, want, err)
				}
			}
			load(c, tc.want-1-tc.first)
			if asked := f.took(); len(asked) != tc.want || len(slices.Compact(asked)) != tc.want {
				t.Errorf("asked %d times: %v", len(asked), asked)
			}
			l, err := c.StoredEpisodeList(ctx, show)
			if err != nil {
				t.Fatal(err)
			}
			lacking := 0
			for _, s := range l.Seasons {
				if !s.Whole && s.Season > 0 {
					lacking++
				}
			}
			if episodes := 2 * (tc.want - 2); len(l.Episodes) != episodes || !l.Listed || lacking != 1 {
				t.Errorf("%d episodes, want %d; listed %v, %d not whole", len(l.Episodes), episodes, l.Listed, lacking)
			}
			load(c, 0)
			load(longCatalog(t, db, f, tc.order, time.Now), 0)
			if asked := f.took(); len(asked) != 0 {
				t.Errorf("asked again: %v", asked)
			}
		})
	}
}

// A season that fails keeps none of the others back, and it alone is asked for the
// next time.
func TestLoadSeasonsOneFails(t *testing.T) {
	for _, order := range []core.EpisodeOrder{tmdbAired, {Source: core.MetadataTVDB, Kind: core.OrderAired}} {
		t.Run(string(order.Source), func(t *testing.T) {
			ctx, show, now := t.Context(), core.ShowKey(70), metadataDate("2026-01-01")
			f := &longShow{status: "Ended", failing: map[int]error{3: errors.New("away")}}
			c := longCatalog(t, store.OpenTest(t), f, order, func() time.Time { return now })
			if _, err := c.RefreshSchedule(ctx, show); err != nil {
				t.Fatal(err)
			}
			if n, err := c.LoadSeasons(ctx, show, []int{1, 2, 3, 4, 5}); n != 4 || err == nil {
				t.Fatalf("loaded %d: %v", n, err)
			}
			f.took()
			f.failing, now = nil, now.Add(10*time.Minute)
			if n, err := c.LoadSeasons(ctx, show, []int{1, 2, 3, 4, 5}); n != 1 || err != nil {
				t.Fatalf("loaded %d: %v", n, err)
			}
			if asked := f.took(); len(asked) != 1 {
				t.Errorf("asked %v", asked)
			}
		})
	}
}

// A show with a key of this server's own, which TMDB cannot have, is no request to
// it, also if the catalogue does not have the show any more.
func TestRefreshScheduleOfOwnKey(t *testing.T) {
	f := &longShow{}
	c := longCatalog(t, store.OpenTest(t), f, tmdbAired, time.Now)
	show, ok := core.AllocatedKey(core.KindShow, 5)
	if !ok {
		t.Fatal("no key")
	}
	if _, err := c.RefreshSchedule(t.Context(), show); err != nil {
		t.Error(err)
	}
	if asked := f.took(); len(asked) != 0 {
		t.Errorf("asked %v", asked)
	}
}
