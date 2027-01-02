package catalog

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func listedKeys(t *testing.T, c *Catalog, query string, args []any) (keys []core.RatingKey) {
	t.Helper()
	rows, err := c.db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

// Page by page, the seasons of a library are the list that asks each season and its
// series, in every order and for every viewer. For a viewer who may see few of many, no
// page asks season by season.
func TestSeasonPagesBySeriesAreTheWholeList(t *testing.T) {
	c, ctx := childLibrary(t)
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET fetched_at=1000+key%3,rating=key%5,year=2000+key%4 WHERE type='season'`); err != nil {
		t.Fatal(err)
	}
	for name, viewer := range childViewers() {
		viewer.Type = core.TypeSeason
		where, args, err := c.storedSeasonsWhere(ctx, viewer, false)
		if err != nil {
			t.Fatal(err)
		}
		for order, q := range map[string]core.BrowseQuery{
			"s.key":                    {},
			"s.key DESC":               {Sort: core.SortKey, Desc: true},
			"s.sort_title, s.key":      {Sort: core.SortTitle},
			"s.sort_title DESC, s.key": {Sort: core.SortTitle, Desc: true},
			"s.fetched_at DESC, s.key": {Sort: core.SortUpdated, Desc: true},
			"s.fetched_at, s.key":      {Sort: core.SortUpdated},
			"s.rating DESC, s.key":     {Sort: core.SortRating, Desc: true},
			"s.year DESC, s.key":       {Sort: core.SortYear, Desc: true},
			"s.content_rating_rank=0, s.content_rating_rank DESC, s.key": {Sort: core.SortContentRating, Desc: true},
			"s.season_added_ts DESC, s.key":                              {Sort: core.SortAdded, Desc: true},
			"s.season_premiere_ts=0, s.season_premiere_ts, s.key DESC":   {Sort: core.SortReleased},
		} {
			want := listedKeys(t, c, "SELECT s.key FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE "+where+" ORDER BY "+order, args)
			q.Filter, q.Limit = viewer, 7
			var got []core.RatingKey
			for q.Offset = 0; q.Offset < max(len(want), 1); q.Offset += q.Limit {
				stats, seen := store.WithQueryStats(core.WithExactListingTotal(ctx))
				page, err := c.BrowseStoredSeasons(stats, q)
				if err != nil {
					t.Fatalf("%s by %s: %v", name, order, err)
				}
				if page.Total != len(want) {
					t.Fatalf("%s by %s: total %d, want %d", name, order, page.Total, len(want))
				}
				got = append(got, titleKeys(page.Items)...)
				for _, stmt := range seen.Statements() {
					if q.Offset == 0 && strings.Contains(stmt.SQL, "WHERE t.key=s.show_key AND") {
						t.Fatalf("%s by %s asks the series of each season: %s", name, order, stmt.SQL)
					}
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s by %s:\n%v, want\n%v", name, order, got, want)
			}
			// A list that is too long to start from its series is read alike.
			got = nil
			for offset := 0; offset < len(want); offset += 7 {
				page, ok, err := c.seasonPageBySeries(core.WithExactListingTotal(ctx), viewer, order, offset, 7, len(want), false)
				if err != nil || !ok {
					t.Fatalf("%s by %s from %d: %v", name, order, offset, err)
				}
				got = append(got, titleKeys(page)...)
			}
			index := map[string]string{"s.sort_title, s.key": "catalog_season_title_page_asc", "s.sort_title DESC, s.key": "catalog_season_title_page_asc",
				"s.season_added_ts DESC, s.key": "catalog_season_added_desc", "s.season_premiere_ts=0, s.season_premiere_ts, s.key DESC": "catalog_season_premiere_asc"}[order]
			if store.DialectOf(c.db) == store.SQLite && len(want) > 9 && (index != "" || strings.HasPrefix(order, "s.key")) {
				page, ok, err := c.lastSeasons(ctx, viewer, index, order, len(want)-9, 7, len(want))
				if err != nil || !ok || !slices.Equal(titleKeys(page), want[len(want)-9:len(want)-2]) {
					t.Errorf("%s by %s from the end: %v (%t, %v), want %v", name, order, titleKeys(page), ok, err, want[len(want)-9:])
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s by %s, long list:\n%v, want\n%v", name, order, got, want)
			}
		}
	}
}

// The newest seasons are read up to the date on which the page ends. The pages are those
// of the whole list, whether every season has a date of its own or all have the same.
func TestNewestSeasonsStopAtTheirLastDate(t *testing.T) {
	c, ctx := childLibrary(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL sorts them")
	}
	where, args, err := c.storedSeasonsWhere(ctx, core.Filter{Type: core.TypeSeason, MaxContentRating: "TV-14"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, date := range []string{"1000", "0", "1000+key%3", "1000+key%40", "key-3000000000000000"} {
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET fetched_at=`+date+` WHERE type='season'`); err != nil {
			t.Fatal(err)
		}
		want := listedKeys(t, c, "SELECT s.key FROM catalog_titles s WHERE "+where+" ORDER BY s.fetched_at DESC, s.key", args)
		for _, limit := range []int{1, 7, len(want), 1000} {
			var got []core.RatingKey
			for offset := 0; offset < len(want); offset += limit {
				got = append(got, newest(t, ctx, c, where, args, offset, limit)...)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("dates %s, pages of %d:\n%v, want\n%v", date, limit, got, want)
			}
		}
	}
	// One date for all: the page is found by key, not by sorting all of them.
	query, bound := c.newestSeasonsSQL(where, args, 0, 7)
	rows, err := c.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, bound...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, step)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan, func(step string) bool { return strings.Contains(step, "fetched_at=? AND key>") }) {
		t.Errorf("the seasons of one date are not read by key:\n%s", strings.Join(plan, "\n"))
	}
}

func newest(t *testing.T, ctx context.Context, c *Catalog, where string, args []any, offset, limit int) []core.RatingKey {
	t.Helper()
	query, bound := c.newestSeasonsSQL(where, args, offset, limit)
	titles, err := c.queryPagedTitles(ctx, query, bound...)
	if err != nil {
		t.Fatal(err)
	}
	return titleKeys(titles)
}
