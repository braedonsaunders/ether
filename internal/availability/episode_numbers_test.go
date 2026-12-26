package availability

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

// season stores a US series with one season and the listed days of its episodes.
func (x *episodeServer) season(id int64, name string, season int, days ...time.Time) {
	x.t.Helper()
	show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id}, Title: name, Year: 2025, Language: "en",
		Countries: []string{"United States of America"}, Released: days[0], LeafCount: len(days)}
	put := func(t core.Title) {
		if err := x.cat.UpsertTitle(x.t.Context(), t, true); err != nil {
			x.t.Fatal(err)
		}
	}
	put(show)
	put(core.Title{Key: core.SeasonKey(id, season), Type: core.TypeSeason, ShowKey: show.Key, Season: season, Title: "Season", Released: days[0], ChildCount: len(days)})
	for n, day := range days {
		put(core.Title{Key: core.EpisodeKey(id, season, n+1), Type: core.TypeEpisode, ShowKey: show.Key, ParentKey: core.SeasonKey(id, season), ShowTitle: name, ShowYear: 2025, ShowIDs: show.IDs,
			Season: season, Episode: n + 1, Title: "Episode", Language: "en", Released: day})
	}
}

func (x *episodeServer) sees(id int64, season, episode int) bool {
	x.t.Helper()
	key := core.EpisodeKey(id, season, episode)
	return x.svc.visibleGateKeys(x.t.Context(), x.svc.currentGatePolicy(), []core.RatingKey{key})[key]
}

// TMDB lists one season with a long pause, and copies call what comes after it a season
// of its own. How it is divided is asked for once, behind the feed.
func TestACopyNamedByAnotherSeasonShowsItsEpisode(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	var days []time.Time
	for n := range 13 {
		days = append(days, x.at("2026-01-01").AddDate(0, 0, 7*n))
	}
	for n := range 12 {
		days = append(days, x.at("2026-10-02").AddDate(0, 0, 7*n))
	}
	x.season(1, "Paper Lantern", 1, days...) // episode 24 on 2026-12-11
	x.season(2, "Harbour Wives", 18, days[13:]...)
	x.season(3, "Copper Kettle", 5, days[13:]...)
	for n, day := range days[13:] {
		x.exec(`INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date) VALUES(?,'tvdb','aired',9,?,?,0,?)`, int64(core.ShowKey(3)), n+1, int64(core.EpisodeKey(3, 5, n+1)), day.Format(time.DateOnly))
	}
	x.exec(`INSERT INTO catalog_order_manifest(show_key,provider,order_kind,fetched_at) VALUES(?,'tvdb','aired',1)`, int64(core.ShowKey(3)))
	x.exec(`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,fetched_at) VALUES(?,'tvdb','aired',9,?,'','','','',12,1)`, int64(core.ShowKey(3)), int64(core.SeasonKey(3, 9)))
	asked := 0
	x.cat.SetSeasonParts(catalog.SeasonParts{
		Automatic: func(context.Context, core.RatingKey) (bool, error) { return true, nil },
		Fetch: func(_ context.Context, id int64) ([]core.SeasonSplit, error) {
			asked++
			if id != 1 {
				t.Errorf("asked for the parts of %d", id)
			}
			return []core.SeasonSplit{{Season: 2, Offset: 13, Length: 12}}, nil
		},
	})
	early := x.post("Paper.Lantern.S02E12.1080p.WEB.H264-QUAY") // two weeks before nobody would guess it
	x.post("Paper.Lantern.S02E11.1080p.WEB.H264-QUAY")
	x.post("Harbour.Wives.S21E11.1080p.WEB.H264-QUAY")
	x.post("Copper.Kettle.S09E12.1080p.WEB.H264-QUAY") // by its number only in the other source
	x.until("2026-12-11 12:40")
	for _, want := range []struct {
		id              int64
		season, episode int
		shown           bool
	}{{1, 1, 24, true}, {1, 1, 25, true}, {1, 1, 23, false}, {2, 18, 11, true}, {2, 18, 12, false}, {2, 18, 10, false}, {3, 5, 12, true}, {3, 5, 11, false}} {
		if got := x.sees(want.id, want.season, want.episode); got != want.shown {
			t.Errorf("series %d, S%02dE%02d: shown=%v, want %v", want.id, want.season, want.episode, got, want.shown)
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times how the season is divided", asked)
	}
	// The stored copy plays the episode it has opened, and no other.
	res := x.svc.d.Validator.(episodeCheck).Service
	for episode, want := range map[int]bool{25: true, 24: false} {
		title, err := x.cat.CachedTitle(t.Context(), core.EpisodeKey(1, 1, episode))
		if err != nil {
			t.Fatal(err)
		}
		if got := res.RememberedReleaseAllowed(t.Context(), title, early); got != want {
			t.Errorf("S02E12 plays episode %d: %v, want %v", episode, got, want)
		}
	}
}

func (x *episodeServer) exec(query string, args ...any) {
	x.t.Helper()
	if _, err := x.svc.db.ExecContext(x.t.Context(), query, args...); err != nil {
		x.t.Fatal(err)
	}
}
