package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var pageOrders = []core.SortOrder{core.SortTitle, core.SortAdded, core.SortReleased, core.SortYear, core.SortRating, core.SortDuration, core.SortUpdated, core.SortPopularity, core.SortContentRating}

// sortPageFixture holds films, and series with a season and an episode each. A fifth
// of them has no year, length, rating or age rating, and no two that have share a
// value, but for the age ratings.
func sortPageFixture(t *testing.T, n int) *Catalog {
	t.Helper()
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	// Every value follows from the release hour. A fixed one has the same titles come first
	// at any time of day: how many a limited viewer's page passes over depends on that.
	latest := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	for i := range n {
		age := []string{"", "PG", "G", "PG-13", "R"}[i/5%5]
		id := int64(100 + i)
		released := latest.Add(-time.Duration(i+1) * time.Hour)
		titles = append(titles,
			core.Title{Key: core.MovieKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeMovie, ContentRating: age, Title: fmt.Sprintf("Film %06d", i*7919%n), Released: released},
			core.Title{Key: core.ShowKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeShow, ContentRating: age, Title: fmt.Sprintf("Series %06d", i*7919%n), Released: released},
			core.Title{Key: core.SeasonKey(id, 1), Type: core.TypeSeason, ContentRating: age, ShowKey: core.ShowKey(id), Season: 1, ChildCount: 1, Title: "Season 1", Released: released},
			core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, ContentRating: age, ShowKey: core.ShowKey(id), Season: 1, Episode: 1, Title: "Episode", Released: released})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	const value = `(released_ts/3600)%100000`
	const some = `CASE WHEN ` + value + `%5=0 THEN 0 ELSE ` + value + ` END`
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET fetched_at=1000+`+value+`,
		sort_title=CAST(1000000+(`+value+`*7919)%100003 AS TEXT), year=`+some+`, runtime_sec=`+some+`, rating=`+some+`,
		season_premiere_ts=CASE WHEN type<>'season' OR `+value+`%5=0 THEN 0 ELSE released_ts END,
		popularity=CASE WHEN type IN ('movie','show') THEN 1+`+value+` ELSE 0 END`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	return c
}

func pageOrderName(q core.BrowseQuery, app string) string {
	return fmt.Sprintf("%s %s descending=%t %s limit=%q", q.Filter.Type, q.Sort, q.Desc, app, q.Filter.MaxContentRating)
}

func eachPageOrder(ctx context.Context, visit func(ctx context.Context, name string, q core.BrowseQuery)) {
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode} {
		for _, sort := range pageOrders {
			for _, desc := range []bool{false, true} {
				for _, app := range []string{"console", "client"} {
					for _, limit := range []string{"", "PG-13"} {
						ctx := ctx
						if app == "client" {
							ctx = core.WithClientCatalogueCount(ctx)
						}
						q := core.BrowseQuery{Sort: sort, Desc: desc, NoTotal: true, Filter: core.Filter{Type: typ, MaxContentRating: limit}}
						visit(ctx, pageOrderName(q, app), q)
					}
				}
			}
		}
	}
}

// ordersPastForbidden begin with the titles that this viewer may not see, and ask
// each of them.
var ordersPastForbidden = map[string]bool{
	`season contentRating descending=true console limit="PG-13"`:  true,
	`season contentRating descending=true client limit="PG-13"`:   true,
	`episode contentRating descending=true console limit="PG-13"`: true,
	`episode contentRating descending=true client limit="PG-13"`:  true,
}

// The first page of every order costs what it shows, not what the library holds. Also
// where only five of a type have a year, a length or a rating.
func TestFirstPageOfEveryOrderCostsWhatItShows(t *testing.T) {
	t.Run("most have a value", func(t *testing.T) { firstPagesCostWhatTheyShow(t, false) })
	t.Run("few have a value", func(t *testing.T) { firstPagesCostWhatTheyShow(t, true) })
}

func firstPagesCostWhatTheyShow(t *testing.T, few bool) {
	steps := func(n int) map[string]int64 {
		c := sortPageFixture(t, n)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's work")
		}
		if few {
			if _, err := c.db.ExecContext(t.Context(), `UPDATE catalog_titles SET year=0,runtime_sec=0,rating=0 WHERE key NOT IN (
				SELECT key FROM (SELECT key,ROW_NUMBER() OVER (PARTITION BY type ORDER BY key) AS n FROM catalog_titles) WHERE n<=5)`); err != nil {
				t.Fatal(err)
			}
		}
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		out := map[string]int64{}
		eachPageOrder(t.Context(), func(ctx context.Context, name string, q core.BrowseQuery) {
			// The orders before have left some of its titles in memory, more of a small
			// library's.
			c.writeGen.Add(1)
			measured, stats := store.WithQueryStats(ctx)
			q.Limit = 10
			page, err := c.Browse(measured, q)
			if err != nil || len(page.Items) != 10 {
				t.Fatalf("%s: %d titles, %v", name, len(page.Items), err)
			}
			out[name] = stepsOf(t, c, stats)
		})
		return out
	}
	small, large := steps(150), steps(1500)
	for _, order := range slices.Sorted(maps.Keys(small)) {
		if n := small[order]; large[order] > 2*n && !ordersPastForbidden[order] {
			t.Errorf("%s: %d steps with 150 of each, %d with 1,500", order, n, large[order])
		}
	}
}

func stepsOf(t *testing.T, c *Catalog, stats *store.QueryStats) (steps int64) {
	t.Helper()
	for _, stmt := range stats.Statements() {
		for _, args := range stmt.Args {
			n, err := store.SQLiteStatementSteps(t.Context(), c.db, stmt.SQL, args)
			if err != nil {
				t.Fatal(err)
			}
			steps += n
		}
	}
	return steps
}

// A page goes on from the one before, also where one age rating ends and the next begins,
// and where the titles without a value begin.
func TestPagesGoOnWhereTheOneBeforeEnded(t *testing.T) {
	small, large := 100, 1000
	worst := map[int]map[string]int64{small: {}, large: {}}
	for n, steps := range worst {
		c := sortPageFixture(t, n)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's work")
		}
		c.FreezeCacheMinute() // A minute that ends in between has every title of the later orders read again.
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		eachPageOrder(t.Context(), func(ctx context.Context, name string, q core.BrowseQuery) {
			switch {
			case !core.ClientCatalogueCount(ctx) || q.Filter.MaxContentRating != "" || q.Filter.Type == core.TypeSeason:
				return // Seasons and the console's films are read from the start.
			case !slices.Contains([]core.SortOrder{core.SortYear, core.SortRating, core.SortDuration, core.SortContentRating}, q.Sort) ||
				q.Sort == core.SortContentRating && q.Filter.Type != core.TypeEpisode:
				return
			}
			q.Limit = 10
			for ; q.Offset < n; q.Offset += q.Limit {
				measured, stats := store.WithQueryStats(ctx)
				page, err := c.Browse(measured, q)
				if err != nil || len(page.Items) != q.Limit {
					t.Fatalf("%s from %d: %d titles, %v", name, q.Offset, len(page.Items), err)
				}
				steps[name] = max(steps[name], stepsOf(t, c, stats))
			}
		})
	}
	for _, order := range slices.Sorted(maps.Keys(worst[small])) {
		if n := worst[small][order]; worst[large][order] > 2*n {
			t.Errorf("%s: a page takes up to %d steps with %d of each, %d with %d", order, n, small, worst[large][order], large)
		}
	}
}

// Page by page every order gives each title once and where it belongs, also where the
// titles without a value begin.
func TestEveryOrderPageByPage(t *testing.T) {
	const n = 40
	c := sortPageFixture(t, n)
	// Some of each have a level from before the present scale.
	if _, err := c.db.ExecContext(t.Context(), `UPDATE catalog_titles SET content_rating_rank=CASE WHEN (released_ts/3600)%100000%13=1 THEN 8 ELSE 7 END WHERE (released_ts/3600)%100000%13 IN (1,2)`); err != nil {
		t.Fatal(err)
	}
	eachPageOrder(t.Context(), func(ctx context.Context, name string, q core.BrowseQuery) {
		direction := " ASC"
		if q.Desc {
			direction = " DESC"
		}
		column, last, key := map[core.SortOrder]string{core.SortTitle: "sort_title", core.SortAdded: "released_ts", core.SortReleased: "released_ts", core.SortYear: "year", core.SortRating: "rating",
			core.SortDuration: "runtime_sec", core.SortUpdated: "fetched_at", core.SortPopularity: "popularity", core.SortContentRating: "content_rating_rank"}[q.Sort], "", "key"
		switch {
		case q.Sort == core.SortReleased && q.Filter.Type == core.TypeSeason:
			column, last = "season_premiere_ts", "(season_premiere_ts=0), "
			if !q.Desc {
				key = "key DESC"
			}
		case q.Sort == core.SortContentRating:
			last = "(content_rating_rank=0), "
		}
		where := ""
		if q.Filter.MaxContentRating != "" {
			where = " AND content_rating_rank BETWEEN 1 AND 3"
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE type=?`+where+` ORDER BY `+last+column+direction+`, `+key, string(q.Filter.Type))
		if err != nil {
			t.Fatal(err)
		}
		var want []core.RatingKey
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			want = append(want, key)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		var got []core.RatingKey
		for q.Limit = 7; q.Offset < len(want); q.Offset += q.Limit {
			page, err := c.Browse(ctx, q)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, title := range page.Items {
				got = append(got, title.Key)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", name, got, want)
		}
	})
}
