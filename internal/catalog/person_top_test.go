package catalog

import (
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func openTopCatalog(t *testing.T) (*Catalog, *sql.DB, func(string, ...any)) {
	t.Helper()
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := New(db, nil, config.Catalog{}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, db, func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
}

// creditedByRows is the order from the rows themselves: every title that credits the
// person, by popularity and then by key.
func creditedByRows(t *testing.T, db *sql.DB, person int64, types string, limit int) (out []core.RatingKey) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT DISTINCT t.key,t.popularity FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
		WHERE cr.person_tmdb=? AND t.adult=0 AND t.type IN (`+types+`) AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=t.key)
		ORDER BY t.popularity DESC,t.key LIMIT ?`, person, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var popularity float64
		if err := rows.Scan(&key, &popularity); err != nil {
			t.Fatal(err)
		}
		out = append(out, core.RatingKey(key))
	}
	return out
}

func TestPersonTitlesComeInTheOrderOfTheirPopularity(t *testing.T) {
	c, db, exec := openTopCatalog(t)
	ctx := t.Context()
	add := func(key core.RatingKey, typ core.MediaType, popularity float64, adult int, people ...int64) {
		t.Helper()
		exec(`INSERT INTO catalog_titles(key,type,title,popularity,adult,browsable) VALUES(?,?,'T',?,?,1)`, key, typ, popularity, adult)
		for _, person := range people {
			exec(`INSERT INTO catalog_credits(key,person_tmdb,name,kind) VALUES(?,?,'P','cast'),(?,?,'P','director')`, key, person, key, person)
		}
	}
	for i := range int64(300) {
		add(core.MovieKey(1000+i), core.TypeMovie, float64(i*37%101), int(i%50/49), 1+i%3, 9)
		add(core.ShowKey(1000+i), core.TypeShow, float64(i*53%97), 0, 1+i%2, 9)
	}
	for i := range 20 {
		add(core.EpisodeKey(core.ShowKey(1000).TMDB(), 1, i+1), core.TypeEpisode, 0, 0, 2, 9, 77)
	}
	exec(`INSERT INTO catalog_identity_alias(old_key,canonical_key) VALUES(?,?)`, core.MovieKey(1098), core.MovieKey(1099))
	all := []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeEpisode}
	compare := func(when string) {
		t.Helper()
		for _, limit := range []int{1, 24, 1000} {
			many, err := c.PersonCreditsMany(ctx, []int64{1, 2, 3, 9, 77, 5555, 0}, all, limit)
			if err != nil {
				t.Fatal(err)
			}
			for _, person := range []int64{1, 2, 3, 9, 77, 5555} {
				want := creditedByRows(t, db, person, `'movie','show','episode'`, limit)
				got, err := c.PersonCreditKeys(ctx, person, all, limit)
				if err != nil || !slices.Equal(got, want) {
					t.Fatalf("%s: person %d, %d titles: got %v want %v, %v", when, person, limit, got, want, err)
				}
				var credited []core.RatingKey
				for _, credit := range many[person] {
					credited = append(credited, credit.Key)
				}
				if credited = slices.Compact(credited); !slices.Equal(credited, want) {
					t.Fatalf("%s: credits of person %d in the order %v, want %v", when, person, credited, want)
				}
			}
			if got, err := c.PersonCreditKeys(ctx, 9, []core.MediaType{core.TypeShow}, limit); err != nil || !slices.Equal(got, creditedByRows(t, db, 9, `'show'`, limit)) {
				t.Fatalf("%s: series alone: %v, %v", when, got, err)
			}
		}
	}
	compare("at first")
	add(core.MovieKey(2000), core.TypeMovie, 1000, 0, 1, 9)
	compare("with a new title")
	exec(`UPDATE catalog_titles SET popularity=5000 WHERE key=?`, core.MovieKey(1001))
	exec(`UPDATE catalog_titles SET adult=1 WHERE key=?`, core.MovieKey(1002))
	compare("with another popularity")
	// While the search file is opened or made, the titles themselves are asked.
	c.searchFile.onDisk = true
	ix := c.searchFile.index.Swap(nil)
	compare("without the search file")
	c.searchFile.index.Store(ix)
	add(core.MovieKey(2001), core.TypeMovie, 2000, 0, 1, 9)
	compare("with a title that the search file has not heard of")
}

// Whoever opens a person or searches for one waits for the person's own credits, and not
// for a single title or the popularity of all of them.
func TestPersonTitlesAreOrderedWithoutReadingAny(t *testing.T) {
	c, _, exec := openTopCatalog(t)
	add := func(key core.RatingKey, typ core.MediaType, popularity float64) {
		t.Helper()
		exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,?,'T',?,1)`, key, typ, popularity)
		exec(`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES(?,7,'P')`, key)
	}
	for i := range 5 {
		add(core.MovieKey(int64(100+i)), core.TypeMovie, float64(i+1))
	}
	for i := range 600 {
		add(core.EpisodeKey(50, 1+i/30, 1+i%30), core.TypeEpisode, 0)
	}
	ix, err := c.namesIndex(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.catchUpSearch(t.Context(), ix); err != nil {
		t.Fatal(err)
	}
	for _, whole := range []bool{true, false} {
		c.searchFile.onDisk = true // no search takes in changes
		if !whole {
			c.searchFile.index.Store(nil)
		}
		ctx, stats := store.WithQueryStats(t.Context())
		stats.TrackAllStatements()
		got, err := c.PersonCreditKeys(ctx, 7, []core.MediaType{core.TypeMovie, core.TypeShow}, 24)
		if err != nil || len(got) != 5 || got[0] != core.MovieKey(104) {
			t.Fatalf("got %v, %v", got, err)
		}
		titles := int64(0)
		for _, q := range stats.Statements() {
			if strings.Contains(q.SQL, "catalog_rank") {
				t.Errorf("the popularity of all titles is read: %s", q.SQL)
			}
			if strings.Contains(q.SQL, "t.popularity FROM wanted w") {
				titles += q.Rows
			}
		}
		if want := map[bool]int64{true: 0, false: 5}[whole]; titles != want {
			t.Errorf("with the search file %v: %d titles are read, want %d", whole, titles, want)
		}
	}
}
