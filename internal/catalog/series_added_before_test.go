package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Series added before or after a date, for dates on both sides of 1970, where a date of
// zero stands for an unknown one. A series counts as added with its latest aired episode.
// Read by release date, the rows of a large library lie all over the table.
func TestSeriesAddedBeforeAndAfterADate(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithExactListingTotal(t.Context())
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	day := func(year int) time.Time { return time.Date(year, 3, 1, 0, 0, 0, 0, time.UTC) }
	var titles []core.Title
	for i, show := range []struct{ premiere, episode time.Time }{
		{day(1951), day(1955)}, {day(1951), time.Time{}}, {day(1951), time.Unix(0, 0)}, {day(1990), day(2020)}, {day(2015), day(2027)},
	} {
		key := core.ShowKey(int64(i + 1))
		titles = append(titles,
			core.Title{Key: key, Type: core.TypeShow, Title: "Series", Released: show.premiere, LastAirDate: show.premiere},
			core.Title{Key: core.EpisodeKey(int64(i+1), 1, 1), Type: core.TypeEpisode, ShowKey: key, Season: 1, Episode: 1, Title: "Episode", Released: show.episode})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		date          int
		before, after int
	}{{1953, 1, 4}, {1960, 2, 3}, {1980, 3, 2}, {2000, 3, 2}, {2018, 4, 1}, {2025, 5, 0}, {2030, 5, 0}} {
		for name, want := range map[string]int{"before": tc.before, "after": tc.after} {
			f := core.Filter{Type: core.TypeShow, AddedBefore: day(tc.date).Unix()}
			if name == "after" {
				f.AddedAfter, f.AddedBefore = f.AddedBefore, 0
			}
			page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortTitle, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			if page.Total != want || len(page.Items) != want {
				t.Errorf("%s %d: %d series, total %d, want %d", name, tc.date, len(page.Items), page.Total, want)
			}
		}
	}
	if store.DialectOf(c.db) != store.SQLite {
		return
	}
	where, args, err := c.browseWhere(ctx, core.Filter{Type: core.TypeShow, AddedBefore: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := c.db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT COUNT(*) FROM catalog_titles t WHERE "+where, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(step, "SEARCH t ") && strings.Contains(step, "released_ts<") {
			t.Errorf("the series are read by release date: %s", step)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
