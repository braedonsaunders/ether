package catalog

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func genreWindowCatalog(t *testing.T) *Catalog {
	t.Helper()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	numbers := "WITH RECURSIVE s(n) AS (SELECT 0 UNION ALL SELECT n+1 FROM s WHERE n<1999) "
	now := time.Now().Unix()
	for typ, first := range map[string]core.RatingKey{"movie": core.MovieKey(1), "show": core.ShowKey(1)} {
		exec(numbers+`INSERT INTO catalog_titles(key,type,title,sort_title,released_ts,browsable,detail,popularity,rating,vote_count)
			SELECT CAST(? AS BIGINT)+n,CAST(? AS TEXT),'t','t',CAST(? AS BIGINT)-n*86400,1,1,(n*7)%50,(n/7)%10,500 FROM s`, int64(first), typ, now-3600)
		exec(numbers+`INSERT INTO catalog_genres(key,genre) SELECT CAST(? AS BIGINT)+n,'Drama' FROM s WHERE n%3<>0`, int64(first))
		exec(numbers+`INSERT INTO catalog_genres(key,genre) SELECT CAST(? AS BIGINT)+n,'Western' FROM s WHERE n%40=0`, int64(first))
		exec(numbers+`INSERT INTO catalog_keywords(key,keyword) SELECT CAST(? AS BIGINT)+n,'anime' FROM s WHERE n%30=0`, int64(first))
	}
	if _, err := c.RebuildRank(t.Context()); err != nil {
		t.Fatal(err)
	}
	return c
}

func titleKeys(titles []core.Title) (keys []core.RatingKey) {
	for _, title := range titles {
		keys = append(keys, title.Key)
	}
	return keys
}

func TestGenreWindowIsTheFirstPageOfTheGenre(t *testing.T) {
	c := genreWindowCatalog(t)
	c.FreezeCacheMinute()
	since := core.DateFilter{Op: ">=", Unix: time.Now().AddDate(0, 0, -200).Unix()}
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		for _, genre := range []string{"Drama", "Western", "anime", "Nothing"} {
			for name, q := range map[string]core.BrowseQuery{
				"popular": {Sort: core.SortPopularity},
				"rated":   {Sort: core.SortPopularity, Filter: core.Filter{MinRating: 7}},
				"new":     {Sort: core.SortReleased, Filter: core.Filter{KnownAddedDate: true, ReleasedFilters: []core.DateFilter{since}}},
			} {
				q.Filter.Type, q.Desc, q.NoTotal, q.Limit = typ, true, true, 100
				q.Filter.Genres = []string{genre}
				if genre == "anime" {
					q.Filter.Genres, q.Filter.Anime = nil, true
				}
				want, err := c.Browse(t.Context(), q)
				if err != nil {
					t.Fatal(err)
				}
				if q.GenreWindow = true; genre != "anime" {
					q.Filter.Genres = []string{strings.ToLower(genre)}
				}
				got, err := c.Browse(t.Context(), q)
				if err != nil {
					t.Fatal(err)
				}
				if (len(want.Items) == 0) != (genre == "Nothing") || !slices.Equal(titleKeys(got.Items), titleKeys(want.Items)) {
					t.Errorf("%s %s %s: %d titles, want %d in their order", typ, genre, name, len(got.Items), len(want.Items))
				}
			}
		}
	}
}

// A large genre is read in steps along the popularity order.
func TestGenreWindowWalkOfALargeGenre(t *testing.T) {
	c := genreWindowCatalog(t)
	ctx := t.Context()
	f := core.Filter{Type: core.TypeMovie, Genres: []string{"Drama"}, MinRating: 5}
	want, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortPopularity, Desc: true, NoTotal: true, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	genre := c.genreIndexFor(f)
	f.Genres = nil
	where, args, err := c.browseWhereForCandidates(ctx, f, false, browseMirrored, c.config(), time.Now().Unix(), false, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.genreRankKeys(ctx, genre, core.TypeMovie, where, args, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 500 || !slices.Equal(got, titleKeys(want.Items)) {
		t.Fatalf("%d titles, want the %d of the browse", len(got), len(want.Items))
	}
}

func TestGenreWindowReadsARareGenreByItsOwnIndex(t *testing.T) {
	c := genreWindowCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	genre := c.genreIndexFor(core.Filter{Type: core.TypeMovie, Genres: []string{"Western"}})
	query, args := genre.sorted(c, "t.popularity", "t.browsable=1", nil, 100)
	rows, err := c.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if text := strings.Join(plan, "\n"); strings.Contains(text, "SCAN") || !strings.Contains(text, "SEARCH t USING INTEGER PRIMARY KEY") ||
		!strings.Contains(text, "catalog_genres_folded_key") {
		t.Fatalf("plan:\n%s", text)
	}
}
