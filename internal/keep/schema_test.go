package keep

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The first tables come out alike whether they had no row and were made anew, or had one
// and got their columns. The row is still there then (TestUpgradeFromEveryStep has more).
func TestFirstTablesAreMadeAnewOrGrow(t *testing.T) {
	shape := func(used bool) []string {
		db := must(store.OpenMemory(store.WithMigrationCeiling(t.Context(), map[string]int{"keep": SchemaStep - 1})))
		t.Cleanup(func() { db.Close() })
		if used {
			must(db.ExecContext(t.Context(), `INSERT INTO keep_titles(title_key,created_at,updated_at) VALUES(?,1,1)`, core.MovieKey(1)))
		}
		check(t, migrateKeep(t, db, 0))
		var rows int
		check(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_titles`).Scan(&rows))
		if rows != int(store.BoolInt(used)) {
			t.Errorf("%d titles afterwards", rows)
		}
		return tablesOf(t, db)
	}
	made, grown := shape(false), shape(true)
	if len(made) < 100 || !slices.Equal(made, grown) {
		t.Errorf("made anew\n%q\nand grown\n%q", made, grown)
	}
}

// An older server beside reads the first tables while they are made anew: neither of the
// two fails, and it goes on with the new ones.
func TestFirstTablesBesideAnOlderServer(t *testing.T) {
	db := must(store.OpenMemory(store.WithMigrationCeiling(t.Context(), map[string]int{"keep": SchemaStep - 1})))
	t.Cleanup(func() { db.Close() })
	if store.DialectOf(db) != store.Postgres {
		t.Skip("only PostgreSQL has two servers")
	}
	older := must(db.BeginTx(t.Context(), nil))
	defer older.Rollback()
	var n int
	check(t, older.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_holds`).Scan(&n)) // held until its end
	done := make(chan error, 1)
	go func() { done <- store.Migrate(t.Context(), db) }()
	for at := 0; at == 0; {
		select {
		case err := <-done:
			t.Fatalf("the tables were made anew under a reader: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		check(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND state='active' AND (query LIKE '%LOCK TABLE keep_holds%' OR query LIKE '%DROP TABLE keep_dispatches%') AND query NOT LIKE '%pg_stat_activity%'`).Scan(&at))
	}
	const pins = `SELECT COUNT(*) FROM keep_holds h JOIN keep_bindings b ON b.hold_id=h.id`
	check(t, older.QueryRowContext(t.Context(), pins).Scan(&n))
	check(t, older.Commit())
	check(t, <-done)
	check(t, db.QueryRowContext(t.Context(), pins).Scan(&n))
}

// tablesOf are the columns and the indexes of Keep's tables, in no order of theirs.
func tablesOf(t *testing.T, db *sql.DB) (out []string) {
	t.Helper()
	columns := `SELECT m.name||'.'||c.name||' '||c.type||' '||c."notnull"||' '||c.pk||' '||COALESCE(c.dflt_value,'') FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type='table' AND m.name LIKE 'keep%'`
	indexes := `SELECT sql FROM sqlite_master WHERE type='index' AND tbl_name LIKE 'keep%' AND sql IS NOT NULL`
	if store.DialectOf(db) == store.Postgres {
		columns = `SELECT table_name||'.'||column_name||' '||data_type||' '||is_nullable||' '||COALESCE(column_default,'') FROM information_schema.columns WHERE table_schema=current_schema() AND table_name LIKE 'keep%'`
		indexes = `SELECT replace(indexdef,current_schema()||'.','') FROM pg_indexes WHERE schemaname=current_schema() AND tablename LIKE 'keep%'`
	}
	for _, query := range []string{columns, indexes} {
		check(t, (&Store{db: db}).each(context.WithoutCancel(t.Context()), query, func(rows *sql.Rows) error {
			var line string
			err := rows.Scan(&line)
			out = append(out, fmt.Sprint(line))
			return err
		}))
	}
	slices.Sort(out)
	return out
}
