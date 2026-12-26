package catalog

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var (
	//go:embed testdata/beta11_people_sqlite.sql
	beta11PeopleSQLite string
	//go:embed testdata/beta11_people_postgres.sql
	beta11PeoplePostgres string
)

// Somebody comes from beta 11, goes back to it and comes again. Beta 11 builds its copy of
// the credits with its own statements each time, so nothing of it may be left that is in
// their way, and no record that says it is there; until it goes it has to be whole.
func TestBetasCopyOfCreditsGoes(t *testing.T) {
	ctx := t.Context()
	postgres := os.Getenv(store.TestPostgresEnv) != ""
	dir := t.TempDir()
	open := func() *sql.DB {
		t.Helper()
		db, _, err := store.OpenWith(ctx, store.Options{DataDir: dir, OnlineUpgrade: true})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	var db *sql.DB
	if postgres {
		db = store.OpenTest(t)
	} else {
		db = open()
		defer func() { db.Close() }()
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const (
		records = `SELECT COUNT(*) FROM schema_migrations WHERE component='catalog' AND version=105 OR component IN ('catalog_search_source_keys','catalog_person_title_rank_backfill','catalog_person_title_rank_pg','catalog_person_credit_order')`
		credits = `SELECT COUNT(*) FROM catalog_search_credits WHERE person_tmdb=7 AND type='movie' AND popularity>=100`
		copied  = `SELECT COUNT(*) FROM catalog_person_title_rank WHERE popularity>=100`
	)
	views := `SELECT COUNT(*) FROM sqlite_schema WHERE type='view' AND name LIKE 'catalog_search_%'`
	if postgres {
		views = `SELECT COUNT(*) FROM pg_views WHERE schemaname=current_schema() AND viewname LIKE 'catalog_search_%'`
	}
	if n := count(records); n != 0 {
		t.Fatalf("%d steps count as done that did nothing: beta 11 would not do them", n)
	}
	title := func(id int64) {
		exec(`INSERT INTO catalog_titles(key,type,title,popularity) VALUES(?,'movie','T',1)`, core.MovieKey(id))
		exec(`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES(?,7,'P')`, core.MovieKey(id))
	}
	for i := range int64(50) {
		title(i + 1)
	}
	want := 50
	for range 2 {
		// Beta 11.
		script := beta11PeopleSQLite
		if postgres {
			script = beta11PeoplePostgres
		}
		exec(script)
		exec(`INSERT INTO catalog_person_title_rank(person_tmdb,key,type,popularity) SELECT person_tmdb,cr.key,'movie',t.popularity FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key`)
		exec(`INSERT INTO schema_migrations(component,version) VALUES('catalog',105),('catalog_person_title_rank_backfill',1),('catalog_person_title_rank_pg',1),('catalog_person_credit_order',1),('catalog_search_source_keys',1)`)
		exec(`DELETE FROM schema_migration_progress WHERE component='catalog_person_title_rank_backfill'`)
		exec(`UPDATE catalog_titles SET popularity=popularity+100`)
		if n := count(credits); n != want {
			t.Fatalf("beta 11 reads %d credits, want %d", n, want)
		}

		// Now this version.
		if postgres {
			if err := store.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
		} else {
			db.Close()
			db = open()
			title(int64(want + 1))
			want++
			exec(`UPDATE catalog_titles SET popularity=popularity+100`)
			if n, recorded := count(copied), count(records); n != want || recorded != 5 {
				t.Fatalf("before it goes the copy has %d credits and %d records, want %d and 5", n, recorded, want)
			}
			work, stop := context.WithCancel(ctx)
			served := make(chan struct{})
			go func() {
				defer close(served)
				store.ServeOnlineWork(work, db, func(key string, err error) { t.Error(key, err) })
			}()
			for count(`SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name LIKE 'catalog_person_title_rank%'`) != 0 {
				time.Sleep(time.Millisecond)
			}
			stop()
			<-served
			if n := count(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'catalog_person_title_rank%'`); n != 0 {
				t.Errorf("%d parts of the copy are left", n)
			}
		}
		if n := count(records); n != 0 {
			t.Errorf("%d records are left: beta 11 takes the copy for complete", n)
		}
		exec(`UPDATE catalog_titles SET popularity=popularity+1`)
		if n := count(views); n != 0 {
			t.Errorf("%d views are left: beta 11 can't make its own", n)
		}
	}
}
