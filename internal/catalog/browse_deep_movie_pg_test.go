package catalog

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresDeepMoviePageMatchesOrdinaryBrowse(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL deep movie page")
	}
	ctx := t.Context()
	c.SetNow(func() time.Time { return time.Unix(1800000000, 0) })
	const count = 16100
	const library core.LibraryID = 17
	// Both sort orders contain groups of 100 equal values. Mark rows inside
	// each requested window so the admission checks also affect the offset.
	_, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles
		(key,type,tmdb_id,title,sort_title,summary,released_ts,browsable,adult,detail,manual_type,manual_library)
		SELECT CAST(? AS bigint)+n,'movie',n,'Movie '||n,lpad(CAST((n-1)/100 AS text),3,'0'),'Summary '||n,
			CASE WHEN special AND n%100=34 THEN 0
				 WHEN special AND n%100=35 THEN 1900000000
				 ELSE 1500000000+(n-1)/100 END,
			CASE WHEN special AND n%100=37 THEN 0 ELSE 1 END,
			CASE WHEN special AND n%100=36 THEN 1 ELSE 0 END,1,
			CASE WHEN special AND n%100 IN (31,32,33) THEN 'movie' ELSE '' END,
			CASE WHEN special AND n%100=31 THEN 17
				 WHEN special AND n%100 IN (32,39) THEN 18 ELSE 0 END
		FROM generate_series(1, CAST(? AS integer)) AS movies(n)
		CROSS JOIN LATERAL (SELECT n/100 IN (10,60) AS special) fixture`, int64(core.MovieKey(0)), count)
	if err != nil {
		t.Fatal(err)
	}

	for _, order := range []struct {
		name   string
		sort   core.SortOrder
		desc   bool
		offset int
		base   int64
	}{
		{"titleSort", core.SortTitle, false, 6000, 6000},
		{"addedAt:desc", core.SortAdded, true, 15000, 1000},
	} {
		for _, scope := range []struct {
			name    string
			library core.LibraryID
			total   int
		}{
			{"all movies", 0, count - 10},
			{"manual library scope", library, count - 14},
		} {
			t.Run(order.name+"/"+scope.name, func(t *testing.T) {
				q := core.BrowseQuery{
					Filter: core.Filter{
						Type: core.TypeMovie, ManualLibraryID: scope.library,
						ExcludeKeys: []core.RatingKey{core.MovieKey(1038), core.MovieKey(6038)},
					},
					Sort: order.sort, Desc: order.desc, Offset: order.offset, Limit: 60,
				}
				want, err := c.Browse(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				request, stats := store.WithQueryStats(core.WithExactListingTotal(ctx))
				got, err := c.Browse(request, q)
				if err != nil {
					t.Fatal(err)
				}
				if !got.TotalExact || !want.TotalExact || got.Total != scope.total || got.Total != want.Total ||
					len(got.Items) != 60 || len(want.Items) != 60 {
					t.Fatalf("got %d/%d titles and totals %d/%d (exact %v/%v), want 60 titles and total %d",
						len(got.Items), len(want.Items), got.Total, want.Total, got.TotalExact, want.TotalExact, scope.total)
				}
				var keys []core.RatingKey
				for i, title := range got.Items {
					original := want.Items[i]
					if title.Key != original.Key || title.Summary != original.Summary || !title.AddedAt.Equal(original.AddedAt) {
						t.Fatalf("offset %d, item %d differs from ordinary browse: got key %v, want %v", q.Offset, i, title.Key, original.Key)
					}
					keys = append(keys, title.Key)
				}
				if !slices.IsSorted(keys) {
					t.Fatalf("keys in the same sort-value group are out of tie order: %v", keys)
				}
				for _, fixture := range []struct {
					id      int64
					visible bool
				}{
					{31, true}, {32, scope.library == 0}, {33, scope.library == 0},
					{34, false}, {35, false}, {36, false}, {37, false}, {38, false}, {39, true},
				} {
					key := core.MovieKey(order.base + fixture.id)
					if slices.Contains(keys, key) != fixture.visible {
						t.Errorf("visibility of movie %v, want %v", key, fixture.visible)
					}
				}
				if !slices.ContainsFunc(stats.Statements(), func(stmt store.StatementStat) bool {
					return strings.Contains(stmt.SQL, "WHERE hit.key=p.page_key LIMIT 1")
				}) {
					t.Fatal("cold exact movie browse did not use bounded payload lookups")
				}
			})
		}
	}
}
