package catalog

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// TMDB joins season 3 into season 2. The episode of the old season stays behind: the series
// doesn't list it, but the library does, and there it is twice, as in v0.4.1. That is known:
// leaving it out took watched episodes away that stand nowhere else. Joining them properly
// has to carry the watched mark over.
func TestEpisodeOfAJoinedSeasonStays(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := metadataDate("2026-01-01")
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const tmdbID = 501
	show := core.Title{Key: core.ShowKey(tmdbID), Type: core.TypeShow, IDs: core.IDs{TMDB: tmdbID},
		ChildCount: 3, Title: "Renumbered show", Released: metadataDate("2020-01-01")}
	if err := c.UpsertDetailedTitle(ctx, show); err != nil {
		t.Fatal(err)
	}
	for _, season := range []int{1, 2} {
		if err := c.UpsertDetailedTitle(ctx, core.Title{
			Key: core.SeasonKey(tmdbID, season), Type: core.TypeSeason, ShowKey: show.Key, Season: season,
			IDs: core.IDs{TMDB: int64(510 + season)}, ChildCount: 1, Released: show.Released,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, season := range []int{0, 1, 2, 3} {
		if err := c.UpsertDetailedTitle(ctx, core.Title{
			Key: core.EpisodeKey(tmdbID, season, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: season,
			Episode: 1, IDs: core.IDs{TMDB: int64(530 + season)}, Title: "Episode", Released: show.Released,
		}); err != nil {
			t.Fatal(err)
		}
	}
	orphan := core.EpisodeKey(tmdbID, 3, 1)
	second := core.EpisodeKey(tmdbID, 2, 1)
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (1,?,1)`, orphan); err != nil {
		t.Fatal(err)
	}

	assert := func(listed, want []int) {
		t.Helper()
		seasons, err := c.Children(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		episodes, err := c.storedShowEpisodes(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		children, err := c.Grandchildren(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		for label, titles := range map[string][]core.Title{"season list": seasons, "season episodes": children, "all episodes": episodes} {
			var got []int
			for _, title := range titles {
				got = append(got, title.Season)
			}
			if !slices.Equal(got, listed) {
				t.Fatalf("%s has seasons %v, want %v", label, got, listed)
			}
		}
		layout, err := c.EpisodeLayout(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		var coords []int
		for _, ep := range layout.Episodes {
			coords = append(coords, ep.Season)
			if ep.ParentKey != core.SeasonKey(tmdbID, ep.Season) {
				t.Fatalf("wrong parent for %+v", ep)
			}
		}
		if !slices.Equal(coords, want) {
			t.Fatalf("episode layout %v, want %v", coords, want)
		}
		release, err := c.ReleaseEpisodeLayout(ctx, show.Key)
		if err != nil {
			t.Fatal(err)
		}
		if _, found := release.Numbers[core.EpisodeNumber{Season: 3, Episode: 1}]; !found {
			t.Fatal("release numbering has lost the episode")
		}
		next, err := c.NextStoredEpisode(ctx, second)
		if err != nil || next.Key != orphan {
			t.Fatalf("next episode: %+v %v", next, err)
		}
	}
	assert([]int{0, 1, 2, 3}, []int{0, 1, 2, 3})
	var available tmdb.TVDetails
	available.ID, available.NumberOfSeasons = tmdbID, 2
	available.Seasons = []tmdb.SeasonSummary{
		{ID: 511, SeasonNumber: 1, EpisodeCount: 1, AirDate: "2020-01-01"},
		{ID: 512, SeasonNumber: 2, EpisodeCount: 1, AirDate: "2020-01-01"},
	}
	refreshed := show
	refreshed.ChildCount = available.NumberOfSeasons
	if err := c.storeShowDetails(ctx, refreshed, &available); err != nil {
		t.Fatal(err)
	}
	assert([]int{0, 1, 2}, []int{0, 1, 2, 3})
	if season, err := c.localDetail(ctx, core.SeasonKey(tmdbID, 3)); err != nil || season.ChildCount != 1 {
		t.Fatalf("the old season doesn't open from its episode: %+v %v", season, err)
	}

	stored, err := c.StoredTitle(ctx, orphan)
	if err != nil || stored.Key != orphan || stored.IDs.TMDB != 533 {
		t.Fatalf("orphan playback identity changed: %+v %v", stored, err)
	}
	var watched int
	if err := db.QueryRowContext(ctx, `SELECT view_count FROM state_watch WHERE user_id=1 AND rating_key=?`, orphan).Scan(&watched); err != nil || watched != 1 {
		t.Fatalf("orphan playback state changed: %d %v", watched, err)
	}
}

// One season has a row, and the episodes of seasons 5 to 9 have none. They were watched, and
// the series was read since. v0.4.1 has them in the library and as the next one, but not
// among the series' seasons.
func TestWatchedEpisodesWithoutASeasonRowStay(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := metadataDate("2026-01-01")
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const tmdbID = 502
	show := core.Title{Key: core.ShowKey(tmdbID), Type: core.TypeShow, IDs: core.IDs{TMDB: tmdbID},
		ChildCount: 1, Title: "Long show", Released: metadataDate("2020-01-01")}
	put := func(titles ...core.Title) {
		t.Helper()
		for _, title := range titles {
			if err := c.UpsertDetailedTitle(ctx, title); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(show, core.Title{Key: core.SeasonKey(tmdbID, 1), Type: core.TypeSeason, ShowKey: show.Key, Season: 1,
		IDs: core.IDs{TMDB: 511}, ChildCount: 1, Released: show.Released})
	want := []int{1, 5, 6, 7, 8, 9}
	for _, season := range want {
		key := core.EpisodeKey(tmdbID, season, 1)
		put(core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show.Key, Season: season, Episode: 1,
			IDs: core.IDs{TMDB: tmdbID}, Title: "Episode", Released: show.Released.AddDate(0, season, 0)})
		if season == 9 {
			continue
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES (1,?,1,?)`, key, season); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(24 * time.Hour)
	put(show)

	seasons, err := c.Children(ctx, show.Key)
	if err != nil {
		t.Fatal(err)
	}
	episodes, err := c.storedShowEpisodes(ctx, show.Key)
	if err != nil {
		t.Fatal(err)
	}
	children, err := c.Grandchildren(ctx, show.Key)
	if err != nil {
		t.Fatal(err)
	}
	for name, titles := range map[string][]core.Title{"seasons": seasons, "episodes of the series": children, "all episodes": episodes} {
		var got []int
		for _, title := range titles {
			got = append(got, title.Season)
		}
		if !slices.Equal(got, []int{1}) { // TMDB has no other, and each opens from its episodes
			t.Errorf("%s: seasons %v, want only 1", name, got)
		}
	}
	filter := core.Filter{EpisodeShowKey: show.Key}
	listed, err := c.StoredEpisodesByKey(ctx, filter, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if total, err := c.CountStoredEpisodes(ctx, filter); err != nil || total != len(want) || len(listed) != total {
		t.Errorf("the library lists %d episodes and counts %d, want %d (%v)", len(listed), total, len(want), err)
	}
	if next, err := c.NextStoredEpisode(ctx, core.EpisodeKey(tmdbID, 1, 1)); err != nil || next.Season != 5 {
		t.Errorf("after season 1 comes %+v, %v", next, err)
	}
	// Continue Watching: the viewer has seen all but the last.
	viewer := int64(1)
	last := core.EpisodeKey(tmdbID, 8, 1)
	windows := [][]any{{last, show.Key, 8, 1, "", "", "2020-09-01"}}
	got, err := c.storedSuccessorWindows(ctx, windows, &viewer, false, now, true)
	if keys := got[last]; err != nil || len(keys) != 1 || keys[0] != core.EpisodeKey(tmdbID, 9, 1) {
		t.Errorf("Continue Watching goes on with %v, %v", keys, err)
	}
}
