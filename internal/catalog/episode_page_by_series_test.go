package catalog

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Page by page, the episodes of a library are the list that asks each episode and its
// series, in every order and for every viewer, wherever a page lies.
func TestEpisodePagesBySeriesAreTheWholeList(t *testing.T) {
	c, ctx := childLibrary(t)
	for _, query := range []string{
		`UPDATE catalog_titles SET fetched_at=1000+key%3,rating=key%5,year=2000+key%4,runtime_sec=60*(key%6),sort_title='name '||(key%9) WHERE type='episode'`,
		`UPDATE catalog_titles SET sort_title='series '||(key%7) WHERE type='show'`,
		`CREATE TABLE IF NOT EXISTS state_watch(user_id BIGINT NOT NULL,rating_key BIGINT NOT NULL,view_count INTEGER NOT NULL DEFAULT 0,view_offset_ns BIGINT NOT NULL DEFAULT 0,last_viewed_at BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(user_id,rating_key))`,
		`INSERT INTO state_watch(user_id,rating_key,view_count) SELECT 9,key,1 FROM catalog_titles WHERE type='episode' AND key%4=0`,
	} {
		if _, err := c.db.ExecContext(ctx, query); err != nil {
			t.Fatal(query, err)
		}
	}
	// A playback holds an episode without a date in the list.
	held := listedKeys(t, c, "SELECT key FROM catalog_titles WHERE type='episode' AND released_ts=0 AND adult=0 AND content_rating='TV-PG' ORDER BY key", nil)
	if len(held) == 0 {
		t.Fatal("no episode to hold")
	}
	c.SetPlaybackPins(func(key core.RatingKey) bool { return key == held[0] })
	c.pinVisibility.Store(&pinVisibility{gen: c.pinGen.Load(), at: time.Now().Add(time.Hour), keys: []int64{int64(held[0])}})
	unwatched := true
	for name, viewer := range childViewers() {
		rules := viewer
		rules.ExtraRules, rules.ExtraFallback = nil, ""
		viewer.Type, viewer.ChildVisibility = core.TypeEpisode, &rules
		for _, group := range []*core.FilterGroup{nil, {UserID: 9, Unwatched: &unwatched}} {
			viewer.Group = group
			where, args, err := c.storedEpisodesWhere(ctx, viewer)
			if err != nil {
				t.Fatal(err)
			}
			for order, q := range map[string]core.BrowseQuery{
				"e.key":                    {},
				"e.key DESC":               {Sort: core.SortKey, Desc: true},
				"e.sort_title, e.key":      {Sort: core.SortTitle},
				"e.sort_title DESC, e.key": {Sort: core.SortTitle, Desc: true},
				"e.fetched_at DESC, e.key": {Sort: core.SortUpdated, Desc: true},
				"e.rating DESC, e.key":     {Sort: core.SortRating, Desc: true},
				"e.year, e.key":            {Sort: core.SortYear},
				"e.content_rating_rank=0, e.content_rating_rank, e.key": {Sort: core.SortContentRating},
				"e.released_ts DESC, e.key":                             {Sort: core.SortAdded, Desc: true},
				"e.released_ts=0, e.released_ts, e.key DESC":            {Sort: core.SortReleased},
				"e.released_ts=0, e.released_ts DESC, e.key":            {Sort: core.SortReleased, Desc: true},
				"e.season, e.episode, e.key":                            {Sort: core.SortEpisodeSequence},
				"t.sort_title, e.season, e.episode, e.key": {SortTerms: []core.BrowseSortTerm{
					{Scope: core.TypeShow, Sort: core.SortTitle}, {Scope: core.TypeSeason, Sort: core.SortIndex}, {Sort: core.SortIndex}}},
			} {
				if name != "all of it" && name != "no limits" && group != nil && order != "e.key" {
					continue
				}
				want := listedKeys(t, c, "SELECT e.key FROM catalog_titles e JOIN catalog_titles t ON t.key=e.show_key WHERE "+where+" ORDER BY "+order, args)
				q.Filter, q.Limit = viewer, 7
				plain := core.WithExactListingTotal(ctx)
				var got []core.RatingKey
				for q.Offset = 0; q.Offset < max(len(want), 1); q.Offset += q.Limit {
					page, err := c.BrowseStoredEpisodes(plain, q)
					if err != nil {
						t.Fatalf("%s by %s: %v", name, order, err)
					}
					if page.Total != len(want) {
						t.Fatalf("%s by %s, unwatched %t: total %d, want %d", name, order, group != nil, page.Total, len(want))
					}
					got = append(got, titleKeys(page.Items)...)
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s by %s, unwatched %t:\n%v, want\n%v", name, order, group != nil, got, want)
				}
				by, index, _, back := c.episodeOrder(ctx, q)
				if by == "" {
					continue
				}
				got = nil
				for offset := 0; offset < len(want); offset += 7 {
					page, ok, err := c.episodePageBySeries(plain, viewer, by, offset, 7, len(want), false)
					if err != nil || !ok {
						t.Fatalf("%s by %s from %d: %t %v", name, order, offset, ok, err)
					}
					got = append(got, titleKeys(page)...)
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s by %s, long list:\n%v, want\n%v", name, order, got, want)
				}
				if q.Sort == core.SortReleased && store.DialectOf(c.db) == store.Postgres {
					checkEpisodesByDate(t, c, plain, name+" by "+order, q, want)
				}
				if back && len(want) > 9 && store.DialectOf(c.db) == store.SQLite {
					page, ok, err := c.lastEpisodes(plain, viewer, index, by, len(want)-9, 7, len(want))
					if err != nil || !ok || !slices.Equal(titleKeys(page), want[len(want)-9:len(want)-2]) {
						t.Errorf("%s by %s from the end: %v (%t, %v), want %v", name, order, titleKeys(page), ok, err, want[len(want)-9:])
					}
				}
			}
		}
	}
}

// By date the first pages come from a walk that gives up where it finds too little, and an
// app that asks for no exact total walks on, also from the dated to the undated.
func checkEpisodesByDate(t *testing.T, c *Catalog, ctx context.Context, name string, q core.BrowseQuery, want []core.RatingKey) {
	t.Helper()
	dated := map[core.RatingKey]bool{}
	for _, key := range listedKeys(t, c, "SELECT key FROM catalog_titles WHERE type='episode' AND released_ts<>0", nil) {
		dated[key] = true
	}
	where, args, err := c.storedEpisodesProbeWhere(ctx, q.Filter)
	if err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset < len(want); offset += 7 {
		page := want[offset:min(offset+7, len(want))]
		items, err := c.indexedEpisodeReleaseWindow(ctx, q, where, args, offset, 7)
		if err != nil || !slices.Equal(titleKeys(items), page) {
			t.Errorf("%s walked from %d: %v (%v), want %v", name, offset, titleKeys(items), err, page)
		}
		for _, most := range []int{5000, 1} {
			items, ok, err := c.firstEpisodesByDate(ctx, q, offset, 7, most)
			if err != nil || ok && !slices.Equal(titleKeys(items), page) {
				t.Errorf("%s, the first, from %d: %v (%v), want %v", name, offset, titleKeys(items), err, page)
			}
			if most == 5000 && len(page) == 7 && dated[page[6]] && !ok {
				t.Errorf("%s, the first, from %d: not found", name, offset)
			}
		}
	}
}

// Neither a share by ratings nor a very narrow one makes a page ask episode by episode.
func TestEpisodePagesDoNotAskEachEpisode(t *testing.T) {
	c, ctx := childLibrary(t)
	policy := core.Filter{ExcludeContentRatings: []string{"TV-MA"}}
	viewer := core.Filter{Type: core.TypeEpisode, ExcludeContentRatings: []string{"TV-MA"}, ChildVisibility: &policy}
	rules, ok, err := c.episodesBySeries(ctx, viewer)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if strings.Contains(rules.show, adultKeywordsProbe) {
		t.Errorf("the keywords are looked for with each episode: %s", rules.show)
	}
	if !strings.Contains(rules.show, "FROM catalog_show_episode_ratings") {
		t.Errorf("the series are not asked by their stored counts: %s", rules.show)
	}
	// Nor does the page of a shuffled list, or the number of one series' episodes, ask
	// the whole library.
	series := listedKeys(t, c, "SELECT e.show_key FROM catalog_titles e JOIN catalog_titles t ON t.key=e.show_key WHERE e.type='episode' AND t.content_rating='TV-PG' LIMIT 1", nil)
	one := viewer
	one.EpisodeShowKey = series[0]
	one.ExcludeContentRatings, policy.ExcludeKeywords = nil, []string{"clowns"}
	for name, read := range map[string]func(context.Context) error{
		"a shuffled list": func(ctx context.Context) error {
			_, err := c.BrowseStoredEpisodes(ctx, core.BrowseQuery{Filter: viewer, Limit: 5, NoTotal: true, SortTerms: []core.BrowseSortTerm{{Sort: core.SortRandom, Seed: 7, Seeded: true}}})
			return err
		},
		"one series": func(ctx context.Context) error {
			_, err := c.CountStoredEpisodes(ctx, one)
			return err
		},
	} {
		stats, seen := store.WithQueryStats(ctx)
		if err := read(stats); err != nil {
			t.Fatal(name, err)
		}
		for _, stmt := range seen.Statements() {
			if strings.Contains(stmt.SQL, "catalog_show_episode_ratings") || strings.Contains(stmt.SQL, "WHERE cv.key>") {
				t.Errorf("%s asks the whole library: %s", name, stmt.SQL)
			}
		}
	}
}
