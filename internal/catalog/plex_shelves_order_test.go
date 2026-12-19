package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlexOnDeckPagesProjectedPremiereWithCanonicalShows(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	now := time.Now().UTC().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	c.hasEpisodeLayouts.Store(true)
	since, old := now.AddDate(0, 0, -14), now.AddDate(0, 0, -30)
	alternate, canonical, excluded := core.ShowKey(810), core.ShowKey(811), core.ShowKey(812)
	upsert := func(title core.Title) {
		t.Helper()
		if err := c.UpsertTitle(ctx, title, title.Type == core.TypeShow); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, show := range []core.RatingKey{alternate, canonical, excluded} {
		title := core.Title{Key: show, Type: core.TypeShow, Title: "Show", Released: old}
		if show == alternate {
			title.ManualType = "show"
		}
		upsert(title)
	}
	ep := func(show core.RatingKey, n int, aired time.Time) core.RatingKey {
		key := core.EpisodeKey(show.TMDB(), 1, n)
		upsert(core.Title{Key: key, ShowKey: show, Season: 1, Episode: n, Type: core.TypeEpisode, Title: "Episode", Released: aired})
		return key
	}
	watch := func(key core.RatingKey, at time.Time) {
		exec(`INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES(1,?,1,?)`, key, at.UnixNano())
	}
	// The premiere precedes its anchor by raw number; only the published
	// order makes it the next episode and gives it the S02E01 exception.
	anchor, premiere := ep(alternate, 3, old), ep(alternate, 1, now.Add(-time.Hour))
	exec(`INSERT INTO catalog_order_manifest(show_key,provider,order_kind,fetched_at) VALUES(?,'manual','aired',?)`, alternate, now.Unix())
	for _, season := range []int{1, 2} {
		exec(`INSERT INTO catalog_order_seasons(show_key,provider,order_kind,season,season_key,title,summary,poster,air_date,episode_count,fetched_at)
 VALUES(?,'manual','aired',?,?,'Season','','','',1,?)`, alternate, season, core.SeasonKey(alternate.TMDB(), season), now.Unix())
	}
	for season, key := range map[int]core.RatingKey{1: anchor, 2: premiere} {
		exec(`INSERT INTO catalog_order_episodes(show_key,provider,order_kind,season,episode,episode_key,absolute,air_date)
 VALUES(?,'manual','aired',?,1,?,0,'')`, alternate, season, key)
	}
	watch(anchor, old)
	watch(ep(canonical, 1, old), now.Add(-time.Minute))
	canonicalNext := ep(canonical, 2, old)
	watch(ep(excluded, 1, old), now)
	ep(excluded, 2, old)

	filter := core.Filter{Type: core.TypeEpisode, ExcludeKeys: []core.RatingKey{excluded}}
	for start, want := range []core.RatingKey{canonicalNext, premiere} {
		page, err := c.OnDeckPageSince(ctx, 1, start, 1, filter, true, since)
		if err != nil || page.Total != 2 || len(page.Items) != 1 || page.Items[0].Key != want {
			t.Fatalf("page %d: %+v, %v; want key %v with total 2", start, page, err, want)
		}
	}
	empty, err := c.OnDeckPageSince(ctx, 1, 2, 1, filter, true, since)
	if err != nil || empty.Total != 2 || len(empty.Items) != 0 {
		t.Fatalf("past end: %+v, %v", empty, err)
	}
}
