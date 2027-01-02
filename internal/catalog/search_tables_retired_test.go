package catalog

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var (
	//go:embed testdata/beta11_search_sqlite.sql
	beta11SearchSQLite string
	//go:embed testdata/beta11_search_postgres.sql
	beta11SearchPostgres string
)

// Somebody comes from beta 11, goes back to it and comes again. Its triggers queue every
// changed title, and here nobody works the queue off: they and every record of its steps
// are gone before the first write, so that beta 11 makes all of it anew. Its tables go
// behind the server.
func TestSearchTablesOfABetaAreRetired(t *testing.T) {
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
			t.Fatalf("%.80s: %v", query, err)
		}
	}
	left := func(kind string) (names []string) {
		t.Helper()
		query := `SELECT type||' '||name FROM sqlite_schema WHERE type LIKE ? AND (sql LIKE '%catalog_search_postings%' OR sql LIKE '%catalog_search_lex%' OR sql LIKE '%catalog_search_pending%'
			OR sql LIKE '%catalog_search_fr%' OR sql LIKE '%catalog_search_spellings%' OR name LIKE '%lexicon%') AND name NOT LIKE 'sqlite_auto%'`
		if postgres {
			query = `SELECT kind||' '||name FROM (SELECT 'table' AS kind,relname::text AS name FROM pg_class WHERE relkind='r' AND relnamespace=current_schema()::regnamespace
				UNION ALL SELECT 'trigger',tgname::text FROM pg_trigger WHERE NOT tgisinternal AND tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace=current_schema()::regnamespace)) o
				WHERE kind LIKE ? AND (name LIKE 'catalog_search_postings%' OR name LIKE 'catalog_search_lex%' OR name LIKE 'catalog_search_pending%' OR name LIKE 'catalog_search_fr%'
				OR name LIKE 'catalog_search_spellings%' OR name LIKE '%lexicon%' OR name LIKE 'catalog_search_alias%')`
		}
		rows, err := db.QueryContext(ctx, query, kind)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
		return names
	}
	records := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component LIKE 'catalog_search_rank%' OR component IN ('catalog_stored_search_lexicon','catalog_search_writer_fold')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	film := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Pine", Released: time.Unix(1_000_000_000, 0), Popularity: 5}
	write := func() error {
		c, err := New(db, nil, config.Catalog{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		film.Popularity++
		if err := c.UpsertTitle(ctx, film, true); err != nil {
			return err
		}
		hits, err := findByName(c, ctx, "pine", []core.MediaType{core.TypeMovie}, ExactTitleName, 5)
		if err == nil && len(hits) != 1 {
			t.Errorf("found are %v", hits)
		}
		return err
	}
	if n := records(); n != 0 {
		t.Fatalf("%d steps count as done that did nothing: beta 11 would not do them", n)
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	for turn := range 3 {
		script := beta11SearchSQLite
		if postgres {
			script = beta11SearchPostgres
		}
		exec(script)
		for _, step := range []string{"catalog_stored_search_lexicon", "catalog_search_rank", "catalog_search_rank_order", "catalog_search_writer_fold"} {
			exec(`INSERT INTO schema_migrations(component,version) VALUES(?,1)`, step)
		}
		if err := write(); err != nil {
			t.Fatal(err)
		}
		if !postgres {
			exec(`DELETE FROM catalog_search_pending`) // as beta 11 has worked it off
		}
		if postgres {
			if err := store.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
		} else {
			db.Close()
			db = open()
		}
		if err := write(); err != nil {
			t.Fatalf("after the update: %v", err)
		}
		if n := records(); n != 0 {
			t.Errorf("%d records are left: beta 11 takes its tables for complete", n)
		}
		if triggers := left("trigger"); len(triggers) != 0 {
			t.Errorf("triggers are left: %v", triggers)
		}
		if tables := left("table"); slices.Contains(tables, "table catalog_search_lexicon_progress") || slices.Contains(tables, "table catalog_search_pending") {
			t.Errorf("beta 11 takes its filling for complete, or its triggers for there: %v", tables)
		}
		if turn == 1 || postgres {
			continue // back to beta 11 before the tables are gone
		}
		work, stop := context.WithCancel(ctx)
		served := make(chan struct{})
		go func() {
			defer close(served)
			store.ServeOnlineWork(work, db, func(key string, err error) { t.Error(key, err) })
		}()
		for len(left("table")) != 0 {
			time.Sleep(time.Millisecond)
		}
		stop()
		<-served
	}
	if names := left("%"); len(names) != 0 {
		t.Errorf("left are %s", strings.Join(names, ", "))
	}
}
