package catalog

import (
	"cmp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// All seasons by their premiere, the latest first and those without one last: the page
// is right and costs what it shows, whichever index the database has for it.
func TestSeasonsLatestFirstEndWithTheirPage(t *testing.T) {
	steps := func(shows int) int64 {
		c := newChunkTestCatalog(t)
		if store.DialectOf(c.db) != store.SQLite {
			t.Skip("SQLite's work")
		}
		ctx := t.Context()
		var titles []core.Title
		var want []core.Title
		for i := range shows {
			show := core.Title{Key: core.ShowKey(int64(100 + i)), IDs: core.IDs{TMDB: int64(100 + i)}, Type: core.TypeShow, Title: "Series", Released: time.Unix(1_500_000_000, 0)}
			season := core.Title{Key: core.SeasonKey(int64(100+i), 1), Type: core.TypeSeason, Title: "Season 1", ShowKey: show.Key, Season: 1, ChildCount: 1}
			season.Released = time.Unix(1_500_000_000+int64(i%50)*86400, 0)
			titles = append(titles, show, season)
			if i%5 == 0 {
				season.Released = time.Time{} // its premiere isn't known, see below
			}
			want = append(want, season)
		}
		if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET season_premiere_ts=CASE WHEN (show_tmdb-100)%5=0 THEN 0 ELSE released_ts END WHERE type='season'; ANALYZE`); err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(want, func(a, b core.Title) int {
			if a.Released.IsZero() != b.Released.IsZero() {
				return map[bool]int{false: -1, true: 1}[a.Released.IsZero()]
			}
			return cmp.Or(b.Released.Compare(a.Released), cmp.Compare(a.Key, b.Key))
		})
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		var total int64
		for _, offset := range []int{0, 15, shows - 5} {
			measured, stats := store.WithQueryStats(ctx)
			page, err := c.BrowseStoredSeasons(measured, core.BrowseQuery{Sort: core.SortReleased, Desc: true, Offset: offset, Limit: 10, NoTotal: true, Filter: core.Filter{Type: core.TypeSeason}})
			if err != nil {
				t.Fatal(err)
			}
			expected := want[offset:min(offset+10, len(want))]
			if !slices.EqualFunc(page.Items, expected, func(a, b core.Title) bool { return a.Key == b.Key }) {
				t.Fatalf("%d shows, from %d: %d seasons, want %d: %v", shows, offset, len(page.Items), len(expected), page.Items)
			}
			if offset > 15 {
				continue
			}
			for _, stmt := range stats.Statements() {
				if strings.Contains(stmt.SQL, "season_premiere_ts") {
					n, err := store.SQLiteStatementSteps(ctx, c.db, stmt.SQL, stmt.Args[0])
					if err != nil {
						t.Fatal(err)
					}
					total += n
				}
			}
		}
		return total
	}
	small, large := steps(100), steps(1000)
	if small == 0 || large > 2*small {
		t.Errorf("%d steps with 100 seasons, %d with 1,000", small, large)
	}
}
