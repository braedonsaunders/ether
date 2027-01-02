package pluginitems

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

var (
	//go:embed testdata/beta11_numbers_sqlite.sql
	beta11NumbersSQLite string
	//go:embed testdata/beta11_numbers_postgres.sql
	beta11NumbersPostgres string
)

// Somebody comes from beta 11, goes back to it and comes again. Beta 11 builds its counts
// of digit ranges with its own statements each time, so nothing of them may be left that is
// in their way, and no record that says they are there.
func TestBetasRangeCountsGo(t *testing.T) {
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
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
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
	const records = `SELECT COUNT(*) FROM schema_migrations WHERE component='pluginitems' AND version IN (82,86) OR component='plugin_shelf_projection_backfill' AND version=3`
	if n := count(records); n != 0 {
		t.Fatalf("%d steps count as done that did nothing: beta 11 would not do them", n)
	}
	// Beta 11 stops half way through its filling the first time.
	for _, filled := range []bool{false, true} {
		script := beta11NumbersSQLite
		if postgres {
			script = beta11NumbersPostgres
		}
		exec(script)
		exec(`INSERT INTO schema_migrations(component,version) VALUES('pluginitems',82),('pluginitems',86)`)
		if filled {
			exec(`INSERT INTO schema_migrations(component,version) VALUES('plugin_shelf_projection_backfill',3)`)
		} else {
			exec(`INSERT INTO schema_migration_progress(component,version,cursor) VALUES('plugin_shelf_projection_backfill',3,'{}')`)
		}
		if !postgres {
			exec(`UPDATE plugin_shelf_number_prefix_fill SET started=1,library_id=9`)
		}
		exec(`INSERT INTO plugin_facet_number_count(library_id,level,kind,field,bucket,cnt,search_label) VALUES(1,'','int','size',7,1,'7')`)
		if n := count(`SELECT COUNT(*) FROM plugin_shelf_number_prefix_count`); n != 16 {
			t.Fatalf("beta 11 has %d counts for one number, want 16", n)
		}
		if postgres {
			if err := store.Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
		} else {
			db.Close()
			db = open()
			exec(`UPDATE plugin_facet_number_count SET cnt=2`)
			work, stop := context.WithCancel(ctx)
			served := make(chan struct{})
			go func() {
				defer close(served)
				store.ServeOnlineWork(work, db, func(key string, err error) { t.Error(key, err) })
			}()
			for count(`SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name LIKE 'plugin_shelf_number_prefix%'`) != 0 {
				time.Sleep(time.Millisecond)
			}
			stop()
			<-served
			if n := count(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'plugin_shelf_number_prefix%' OR name LIKE '%shelf_prefix%'`); n != 0 {
				t.Errorf("%d parts of the counts are left", n)
			}
		}
		if n := count(records) + count(`SELECT COUNT(*) FROM schema_migration_progress WHERE component='plugin_shelf_projection_backfill' AND version=3`); n != 0 {
			t.Errorf("%d records are left: beta 11 takes the counts for complete", n)
		}
		exec(`UPDATE plugin_facet_number_count SET cnt=3; DELETE FROM plugin_facet_number_count`)
	}
}
