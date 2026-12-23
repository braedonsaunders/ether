package keep

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// legacyTitles stores 600 films as keep/1 did: three chunks of the seed.
// Every hundredth failed with nothing added; the one after it has such a
// job, but a newer one is queued.
func legacyTitles(t *testing.T, db *sql.DB) {
	t.Helper()
	tx := must(db.BeginTx(t.Context(), nil))
	defer tx.Rollback()
	for i := 1; i <= 600; i++ {
		title := core.MovieKey(int64(i))
		must(tx.ExecContext(t.Context(), `INSERT INTO keep_titles(title_key,created_at,updated_at) VALUES(?,0,0)`, title))
		must(tx.ExecContext(t.Context(), `INSERT INTO keep_bindings(keep_id,title_key) SELECT id,title_key FROM keep_titles WHERE title_key=?`, title))
		must(tx.ExecContext(t.Context(), `INSERT INTO keep_reasons(keep_id,reason,created_at) SELECT id,'owner',0 FROM keep_titles WHERE title_key=?`, title))
		for _, status := range map[int][]string{0: {"failed"}, 1: {"failed", "queued"}}[i%100] {
			must(tx.ExecContext(t.Context(), `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,created_at,updated_at)
 SELECT id,title_key,1,1,'add',?,?,0,0 FROM keep_titles WHERE title_key=?`, status, map[string]string{"failed": "exhausted"}[status], title))
		}
	}
	check(t, tx.Commit())
}

// migrateKeep migrates to one keep version (0: to the end).
func migrateKeep(t *testing.T, db *sql.DB, version int) error {
	t.Helper()
	ctx := t.Context()
	if version != 0 {
		ctx = store.WithMigrationCeiling(ctx, map[string]int{"keep": version})
	}
	if store.DialectOf(db) == store.Postgres {
		// Drop statements prepared before a column is added.
		db.SetMaxIdleConns(0)
		db.SetMaxIdleConns(2)
	}
	return store.Migrate(ctx, db)
}

// A populated database that stops at any keep version, or part way through
// the warnings' seed, reads there without an error from the database, goes
// on to the end, and stores the same warnings; so does a dump taken there.
func TestUpgradeFromEveryStep(t *testing.T) {
	last := 0
	for _, m := range store.MigrationScripts(map[string]int{"keep": 0}) {
		if m.Component == "keep" {
			last = max(last, m.Version)
		}
	}
	finish := func(t *testing.T, db *sql.DB) {
		t.Helper()
		check(t, migrateKeep(t, db, 0))
		s := fixedStore(db)
		checkNeeds(t, s)
		if rows := must(s.AttentionPage(t.Context(), 0, 0, 1000, Evidence{})); len(rows) != 6 {
			t.Fatalf("%d warnings, want 6", len(rows))
		}
		// They are told once, in one message, though nobody told of them before.
		var told []int
		for _, after := range []time.Duration{0, 2 * alertEvery, time.Hour} {
			for _, a := range must(s.DueAlerts(t.Context(), testEpoch.Add(after), nil)) {
				told = append(told, a.Count)
				check(t, s.TellAlert(t.Context(), a, func(context.Context, *sql.Tx) error { return nil }))
			}
		}
		if !slices.Equal(told, []int{6}) {
			t.Fatalf("told %v, want one message of 6", told)
		}
	}
	// The titles are there before the seed (after keep/20) looks for them.
	open := func(t *testing.T, version int) *sql.DB {
		t.Helper()
		db := must(store.OpenMemory(store.WithMigrationCeiling(t.Context(), map[string]int{"keep": version})))
		t.Cleanup(func() { db.Close() })
		legacyTitles(t, db)
		return db
	}
	for v := 1; v <= last; v++ {
		t.Run(fmt.Sprint("keep ", v), func(t *testing.T) {
			db := open(t, min(v, 19))
			check(t, migrateKeep(t, db, v))
			s := fixedStore(db)
			if page, err := s.Page(t.Context(), 0, 1000, Evidence{}); !errors.Is(err, ErrPending) && (err != nil || len(page.Keeps) != 600) {
				t.Errorf("page: %d keeps, %v", len(page.Keeps), err)
			}
			if _, _, err := s.Attention(t.Context()); err != nil && !errors.Is(err, ErrPending) {
				t.Errorf("attention: %v", err)
			}
			if _, err := s.AttentionPage(t.Context(), 0, 0, 1000, Evidence{}); err != nil && !errors.Is(err, ErrPending) {
				t.Errorf("attention page: %v", err)
			}
			if _, err := s.DueAlerts(t.Context(), testEpoch, nil); err != nil && !errors.Is(err, ErrPending) {
				t.Errorf("alerts: %v", err)
			}
			if err := s.refreshNeeds(t.Context(), oneBinding, 100, core.MovieKey(100)); err != nil {
				t.Errorf("refresh: %v", err)
			}
			var dump bytes.Buffer
			check(t, store.ExportLogical(t.Context(), db, &dump))
			finish(t, db)
			dst := store.OpenTest(t)
			check(t, store.ImportLogical(t.Context(), dst, &dump))
			finish(t, dst)
		})
	}
	t.Run("one at a time", func(t *testing.T) {
		db := open(t, 1)
		for v := 2; v <= last; v++ {
			if err := migrateKeep(t, db, v); err != nil {
				t.Fatalf("keep/%d: %v", v, err)
			}
		}
		finish(t, db)
	})
	t.Run("interrupted seed", func(t *testing.T) {
		db := open(t, 19)
		// The second chunk of rows fails; the first one stays.
		drop := `DROP TRIGGER stop_seed`
		if store.DialectOf(db) == store.Postgres {
			must(db.ExecContext(t.Context(), `CREATE FUNCTION stop_seed() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$`))
			must(db.ExecContext(t.Context(), `CREATE TRIGGER stop_seed BEFORE UPDATE OF job_need ON keep_bindings FOR EACH ROW WHEN (NEW.keep_id=500) EXECUTE FUNCTION stop_seed()`))
			drop += ` ON keep_bindings`
		} else {
			must(db.ExecContext(t.Context(), `CREATE TRIGGER stop_seed BEFORE UPDATE OF job_need ON keep_bindings WHEN NEW.keep_id=500 BEGIN SELECT RAISE(ABORT,'injected'); END`))
		}
		for range 2 {
			if err := migrateKeep(t, db, 0); err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("seed: %v", err)
			}
			var at string
			check(t, db.QueryRowContext(t.Context(), `SELECT cursor FROM schema_migration_progress WHERE component=?`, needSeed).Scan(&at))
			if !strings.HasPrefix(at, "256 ") {
				t.Fatalf("stopped at %q", at)
			}
			if _, _, err := fixedStore(db).Attention(t.Context()); !errors.Is(err, ErrPending) {
				t.Fatalf("attention during the seed: %v", err)
			}
		}
		must(db.ExecContext(t.Context(), drop))
		finish(t, db)
	})
}
