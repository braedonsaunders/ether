package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

func TestPersonTitlesComeInTheDailyOrder(t *testing.T) {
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
	compare("before the daily popularity is built")
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	compare("with the daily popularity")
	// A title that came since is in its place, without a new popularity.
	loaded := c.personPopularity.order
	add(core.MovieKey(2000), core.TypeMovie, 1000, 0, 1, 9)
	compare("with a new title")
	if c.personPopularity.order != loaded {
		t.Error("read the popularity again for one new title")
	}
	// Many new ones have it read again, but not for every person that is opened.
	c.personPopularity.order.loaded = c.now().Add(-2 * popularityStale)
	for i := range int64(2 * popularityUnknown) {
		add(core.MovieKey(3000+i), core.TypeMovie, float64(500+i), 0, 1, 9)
	}
	compare("with many new titles")
	if c.personPopularity.order == loaded {
		t.Error("many new titles are looked up one by one for ever")
	}
	// Until the next daily popularity a title keeps its place, as on every other page.
	exec(`UPDATE catalog_titles SET popularity=5000 WHERE key=?`, core.MovieKey(1001))
	if got, err := c.PersonCreditKeys(ctx, 9, all, 1); err != nil || got[0] == core.MovieKey(1001) {
		t.Errorf("before the next daily popularity: %v, %v", got, err)
	}
	c.SetNow(func() time.Time { return time.Now().Add(24 * time.Hour) })
	if _, err := c.RebuildRank(ctx); err != nil {
		t.Fatal(err)
	}
	compare("a day later")
	if c.personPopularity.close(); c.personPopularity.order != nil {
		t.Error("the popularity stays in memory")
	}
}

// A database of a beta has the copy, its triggers and its rows. Nothing writes it from
// the step on, and it goes beside the server.
func TestBetasCopyOfCreditsGoes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := store.OpenPath(store.WithMigrationCeiling(ctx, map[string]int{personTitleRankRetired: 0}), path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE catalog_person_title_rank (person_tmdb INTEGER NOT NULL, key INTEGER NOT NULL, type TEXT NOT NULL, popularity REAL NOT NULL, PRIMARY KEY (key, person_tmdb)) WITHOUT ROWID;
CREATE INDEX catalog_person_title_rank_order ON catalog_person_title_rank(person_tmdb,type,popularity DESC,key);
CREATE VIEW catalog_search_credits AS SELECT r.person_tmdb,r.type,r.popularity,r.key AS canonical_key FROM catalog_person_title_rank r;
CREATE TRIGGER catalog_person_title_rank_credit_insert AFTER INSERT ON catalog_credits BEGIN
 INSERT INTO catalog_person_title_rank SELECT new.person_tmdb,key,type,popularity FROM catalog_titles WHERE key=new.key ON CONFLICT(key,person_tmdb) DO NOTHING; END;
CREATE TRIGGER catalog_person_title_rank_title_update AFTER UPDATE OF popularity ON catalog_titles BEGIN
 UPDATE catalog_person_title_rank SET popularity=new.popularity WHERE key=new.key; END;
CREATE TRIGGER other_package AFTER UPDATE OF title ON catalog_titles BEGIN SELECT a_function_of_another_package(new.key); END;
INSERT INTO schema_migrations(component,version) VALUES('catalog_person_title_rank_backfill',1)`)
	for i := range 50 {
		exec(`INSERT INTO catalog_titles(key,type,title,popularity) VALUES(?,'movie','T',?)`, core.MovieKey(int64(i+1)), i)
		exec(`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES(?,7,'P')`, core.MovieKey(int64(i+1)))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = store.OpenPath(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	count := func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT COUNT(*) FROM sqlite_schema WHERE type IN ('trigger','view') AND (name LIKE 'catalog_person_title_rank%' OR name='catalog_search_credits')`); n != 0 {
		t.Errorf("%d triggers and views still write or read the copy", n)
	}
	exec(`UPDATE catalog_titles SET popularity=popularity+1`)
	// What an older beta asks before it reads its copy.
	if n := count(`SELECT COUNT(*) FROM schema_migrations WHERE component='catalog_person_title_rank_backfill'`); n != 0 {
		t.Error("an older beta takes the copy for complete")
	}
	if n := count(`SELECT COUNT(*) FROM schema_migration_progress WHERE component='catalog_person_title_rank_backfill' AND cursor<>''`); n != 1 {
		t.Error("an older beta takes the copy for one it never had to fill")
	}
	work, stop := context.WithCancel(ctx)
	defer stop()
	served := make(chan struct{})
	go func() {
		defer close(served)
		store.ServeOnlineWork(work, db, func(key string, err error) { t.Error(key, err) })
	}()
	for count(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'catalog_person_title_rank%'`) != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-served
	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&result); err != nil || result != "ok" {
		t.Fatal(fmt.Sprint(result, err))
	}
}

// A person in many episodes and few films, asked for films and series: the episodes' keys
// say already that they are not wanted, so nothing is looked up for them.
func TestPersonTitlesReadNoUnwantedEpisodes(t *testing.T) {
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
	if _, err := c.RebuildRank(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, stats := store.WithQueryStats(t.Context())
	if _, err := c.popularity(ctx, 0); err != nil {
		t.Fatal(err)
	}
	loaded, before := c.personPopularity.order, stats.Reads()
	got, err := c.PersonCreditKeys(ctx, 7, []core.MediaType{core.TypeMovie, core.TypeShow}, 24)
	if err != nil || len(got) != 5 {
		t.Fatalf("got %v, %v", got, err)
	}
	// The person's credits, and which popularity is built.
	if reads := stats.Reads() - before; reads != 2 {
		t.Errorf("%d reads, want 2", reads)
	}
	if c.personPopularity.order != loaded {
		t.Error("the popularity was read again")
	}
	if got, err = c.PersonCreditKeys(ctx, 7, []core.MediaType{core.TypeMovie, core.TypeEpisode}, 24); err != nil || len(got) != 24 {
		t.Errorf("with episodes: %d titles, %v", len(got), err)
	}
}

// Who leaves while the popularity is read neither waits for the end nor ends it for the
// others.
func TestPopularityIsReadOnceForEverybody(t *testing.T) {
	c, _, exec := openTopCatalog(t)
	exec(`INSERT INTO catalog_titles(key,type,title,popularity,browsable) VALUES(?,'movie','T',3,1)`, core.MovieKey(1))
	if _, err := c.RebuildRank(t.Context()); err != nil {
		t.Fatal(err)
	}
	reading := &popularityReading{done: make(chan struct{})}
	c.personPopularity.reading = reading
	leaves, leave := context.WithCancel(t.Context())
	left, stayed := make(chan error), make(chan *popularityOrder)
	go func() { _, err := c.popularity(leaves, 0); left <- err }()
	go func() { order, _ := c.popularity(t.Context(), 0); stayed <- order }()
	leave()
	if err := <-left; err == nil {
		t.Fatal("who left has an answer that is not read yet")
	}
	if !c.beginBackground() {
		t.Fatal("closed")
	}
	c.readPopularityOnce(leaves, reading) // begun by the one who left
	if order := <-stayed; order == nil || order != reading.order {
		t.Fatalf("who stayed: %v, %v", order, reading.err)
	}
	if _, _, ok := c.personPopularity.order.of(core.MovieKey(1)); !ok {
		t.Error("the title is missing")
	}
}
