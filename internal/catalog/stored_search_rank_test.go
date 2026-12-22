package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// Postings carry their title's stored rank from the write that indexes them,
// follow a change of the title's rank, and the upgrade backfill ranks
// postings written before the column existed.
func TestStoredSearchRankIsWrittenKeptAndBackfilled(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	titles := []core.Title{
		{Key: core.MovieKey(41), Type: core.TypeMovie, Title: "Rank Zero", Released: released},
		{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "Rank Some", Released: released, Popularity: 7, VoteCount: 30},
		{Key: core.MovieKey(43), Type: core.TypeMovie, Title: "Rank Top", Released: released, Popularity: 900, VoteCount: 90000},
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		for _, title := range titles {
			want := quantizeSearchImpactRank(title.Popularity, title.VoteCount)
			var wrong, total int
			if err := c.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN impact<>? THEN 1 ELSE 0 END),0),COUNT(*)
				FROM catalog_search_postings WHERE key=? AND substr(gram,1,2)<>'f:'`, want, title.Key).Scan(&wrong, &total); err != nil {
				t.Fatal(err)
			}
			if total == 0 || wrong != 0 {
				t.Fatalf("%s: %s has %d of %d postings without rank %d", when, title.Title, wrong, total, want)
			}
		}
	}
	check("written")

	titles[0].Popularity, titles[0].VoteCount = 50, 2000
	if err := c.upsertMany(ctx, titles[:1], upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	check("after a popularity change")

	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_search_postings SET impact=0`); err != nil {
		t.Fatal(err)
	}
	chunk := rankStoredPostingsChunks(store.DialectOf(c.db))
	for cursor, chunks := "", 0; ; chunks++ {
		if chunks > 10 {
			t.Fatal("the backfill did not finish")
		}
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		next, done, err := chunk(ctx, tx, cursor)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		cursor = next
	}
	check("backfilled")
}

// An existing SQLite posting table moves into the rank-ordered table online:
// writes made during the copy reach the new table, the exchange keeps every
// row, and the moved table is written and searched as a new one is.
func TestSQLitePostingsMoveIntoRankOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite posting table")
	}
	ctx := t.Context()
	released := c.now().Add(-72 * time.Hour)
	var titles []core.Title
	for i := range 40 {
		titles = append(titles, core.Title{Key: core.MovieKey(int64(500 + i)), Type: core.TypeMovie,
			Title: fmt.Sprintf("Moving Picture %d", i), Released: released, Popularity: float64(i), VoteCount: i * 10})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	// The table as the previous release created it.
	if _, err := c.db.ExecContext(ctx, `
PRAGMA legacy_alter_table=ON;
CREATE TABLE old_postings (gram TEXT NOT NULL,key BIGINT NOT NULL,tier INTEGER NOT NULL,kind TEXT NOT NULL,
 year INTEGER NOT NULL,undated INTEGER NOT NULL,band INTEGER NOT NULL,impact INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(gram,key));
INSERT INTO old_postings(gram,key,tier,kind,year,undated,band,impact) SELECT gram,key,tier,kind,year,undated,band,impact FROM catalog_search_postings;
`+postingsDropTriggers+`
DROP TABLE catalog_search_postings;
ALTER TABLE old_postings RENAME TO catalog_search_postings;
CREATE INDEX catalog_search_postings_key ON catalog_search_postings(key,gram,tier);
CREATE INDEX catalog_search_postings_impact ON catalog_search_postings(gram,band DESC,tier,key,kind,year);
`+sqliteStoredPostingTriggers+`
PRAGMA legacy_alter_table=OFF;`); err != nil {
		t.Fatal(err)
	}
	before := postingRows(t, c, "catalog_search_postings")
	step := func(cursor string) (string, bool) {
		t.Helper()
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		next, done, err := rebuildSQLitePostings(ctx, tx, cursor)
		if err != nil {
			t.Fatalf("%s: %v", cursor, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return next, done
	}
	cursor, _ := step("")
	cursor, _ = step(cursor) // start
	cursor, _ = step(cursor) // the first copy
	// Writes during the copy: a rename, a new title, a rank change and a
	// removal.
	titles[0].Title = "Renamed Moving Picture"
	titles[1].Popularity, titles[1].VoteCount = 800, 50000
	added := core.Title{Key: core.MovieKey(900), Type: core.TypeMovie, Title: "Moving Late", Released: released}
	if err := c.upsertMany(ctx, []core.Title{titles[0], titles[1], added}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `DELETE FROM catalog_titles WHERE key=?`, titles[2].Key); err != nil {
		t.Fatal(err)
	}
	for cursor != "exchange" {
		cursor, _ = step(cursor)
	}
	if old, next := postingRows(t, c, "catalog_search_postings"), postingRows(t, c, postingsNext); old != next {
		t.Fatalf("the new table differs before the exchange:\nold  %s\nnext %s", old, next)
	}
	if postingRows(t, c, "catalog_search_postings") == before {
		t.Fatal("the writes during the copy changed no posting")
	}
	moved := postingRows(t, c, "catalog_search_postings")
	for done := false; !done; {
		cursor, done = step(cursor)
	}
	if ddl, err := sqliteTableSQLDB(c, "catalog_search_postings"); err != nil || !strings.Contains(ddl, "WITHOUT ROWID") {
		t.Fatalf("not moved: %q %v", ddl, err)
	}
	if ddl, _ := sqliteTableSQLDB(c, postingsRetired); ddl != "" {
		t.Fatal("the retired table is left")
	}
	if got := postingRows(t, c, "catalog_search_postings"); got != moved {
		t.Fatal("the exchange changed the postings")
	}
	// The moved table is written and searched.
	titles[3].Title = "Moved Picture"
	if err := c.upsertMany(ctx, titles[3:4], upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), "moved", []core.MediaType{core.TypeMovie},
		[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 5, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != titles[3].Key {
		t.Fatalf("search after the move = %+v", page.Items)
	}
}

func TestSQLitePostingsRetirementResumesAfterCrash(t *testing.T) {
	const crashPath = "ETHER_TEST_POSTINGS_RETIRE_CRASH_PATH"
	const crashCursor = "ETHER_TEST_POSTINGS_RETIRE_CRASH_CURSOR"
	const crashExit = 17
	ctx := t.Context()
	ceiling := store.KnownMigrations()
	for component := range ceiling {
		ceiling[component] = 0
	}
	ceiling[storedSearchRankOrder] = 1
	migrate := func(t *testing.T, db *sql.DB) {
		t.Helper()
		if err := store.Migrate(store.WithMigrationCeiling(ctx, ceiling), db); err != nil {
			t.Fatal(err)
		}
	}
	open := func(t *testing.T, path string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(1)
		if _, err := db.ExecContext(ctx, `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; PRAGMA synchronous=NORMAL;`); err != nil {
			t.Fatal(err)
		}
		return db
	}
	if path := os.Getenv(crashPath); path != "" {
		if err := sqlite.RegisterScalarFunction("ether_test_retire_crash", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			os.Exit(crashExit)
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		db := open(t, path)
		cursor := os.Getenv(crashCursor)
		if cursor != "retire:496" && cursor != "retire:497" {
			t.Fatalf("unexpected test cursor %q", cursor)
		}
		// The real migration reaches this trigger after deleting the
		// batch and writing its cursor, but before either is committed.
		if _, err := db.ExecContext(ctx, `CREATE TEMP TRIGGER test_retire_crash AFTER UPDATE ON main.schema_migration_progress
			WHEN NEW.cursor='`+cursor+`' BEGIN SELECT ether_test_retire_crash(); END;`); err != nil {
			t.Fatal(err)
		}
		migrate(t, db)
		t.Fatal("did not reach the requested crash point")
	}

	path := filepath.Join(t.TempDir(), "ether.db")
	db := open(t, path)
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE schema_migrations(component TEXT, version INTEGER, PRIMARY KEY(component, version));
		CREATE TABLE schema_migration_progress(component TEXT, version INTEGER, cursor TEXT, PRIMARY KEY(component, version));
		INSERT INTO schema_migration_progress VALUES('catalog_search_rank_order', 1, 'retire:495');
		CREATE TABLE catalog_search_postings_retired(gram TEXT, key INTEGER, tier INTEGER, impact INTEGER,
			kind TEXT, year INTEGER, undated INTEGER, band INTEGER, PRIMARY KEY(gram, key));
		CREATE INDEX retired_postings_key ON catalog_search_postings_retired(key, gram, tier);
		CREATE INDEX retired_postings_impact ON catalog_search_postings_retired(gram, band DESC, tier, key, kind, year);
		WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<2805)
		INSERT INTO catalog_search_postings_retired(rowid,gram,key,tier,impact,kind,year,undated,band)
		SELECT 2*i,printf('gram%03d',i%47),i,1,2,'movie',2000,0,1 FROM n;
		`+sqliteSearchPostingTable("catalog_search_postings", "catalog_search_postings_entry")+`
		INSERT INTO catalog_search_postings(gram,key,tier,impact,kind,year,undated,band)
		VALUES('live',9,1,2,'movie',2024,0,1);`); err != nil {
		t.Fatal(err)
	}
	for _, trial := range []struct {
		crash, committed string
		rows             int
	}{
		{"retire:496", "retire:495", 2805},
		{"retire:497", "retire:496", 1805},
	} {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSQLitePostingsRetirementResumesAfterCrash$")
		cmd.Env = append(os.Environ(), crashPath+"="+path, crashCursor+"="+trial.crash)
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != crashExit {
			t.Fatalf("expected abrupt exit at %s: %v\n%s", trial.crash, err, output)
		}
		db = open(t, path)
		var cursor string
		if err := db.QueryRowContext(ctx, `SELECT cursor FROM schema_migration_progress`).Scan(&cursor); err != nil || cursor != trial.committed {
			t.Fatalf("after %s: cursor=%q want=%q err=%v", trial.crash, cursor, trial.committed, err)
		}
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_postings_retired`).Scan(&rows); err != nil || rows != trial.rows {
			t.Fatalf("after %s: rows=%d want=%d err=%v", trial.crash, rows, trial.rows, err)
		}
	}
	// Let one online chunk commit, then reject the next cursor. Visible
	// progress should include the committed deletion only, since the
	// earlier process had already completed some of the retirement.
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER test_retire_progress BEFORE UPDATE ON schema_migration_progress
		WHEN NEW.cursor='retire:498' BEGIN SELECT RAISE(ABORT,'stop retirement after one committed chunk'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, _, err := store.OpenWith(store.WithMigrationCeiling(ctx, ceiling), store.Options{
		DataDir: filepath.Dir(path), OnlineUpgrade: true, DeferPlannerStats: true, DeferMigrationScan: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := store.FinishOnlineUpgrade(ctx, db); err == nil || !strings.Contains(err.Error(), "stop retirement after one committed chunk") {
		t.Fatalf("retirement stop: %v", err)
	}
	status := store.UpgradeProgress(ctx, db)
	got := status.Step.Progress
	if !status.Pending() || status.Step.Migration != "catalog_search_rank_order/1" ||
		got == nil || got.RowsDone != 1000 || !got.SinceOpen || got.Chunks != 1 || got.LastCommit == nil {
		t.Fatalf("resumed retirement progress: status=%+v progress=%+v", status, got)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER test_retire_progress`); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatal(err)
	}
	var receipt, progress, retired int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM schema_migrations WHERE component='catalog_search_rank_order' AND version=1),
		(SELECT COUNT(*) FROM schema_migration_progress),
		(SELECT COUNT(*) FROM sqlite_schema WHERE name='catalog_search_postings_retired')`).Scan(&receipt, &progress, &retired); err != nil ||
		receipt != 1 || progress != 0 || retired != 0 {
		t.Fatalf("reopened retirement: receipt=%d progress=%d retired=%d err=%v", receipt, progress, retired, err)
	}
	var live int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_search_postings WHERE gram='live' AND key=9`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("retirement changed the live posting: rows=%d err=%v", live, err)
	}
	if result, err := store.QuickCheck(ctx, db); err != nil || !result.OK {
		t.Fatalf("retirement integrity: %+v, %v", result, err)
	}
}

func sqliteTableSQLDB(c *Catalog, name string) (string, error) {
	tx, err := c.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	return sqliteTableSQL(context.Background(), tx, name)
}

func postingRows(t *testing.T, c *Catalog, table string) string {
	t.Helper()
	var out string
	if err := c.db.QueryRowContext(t.Context(), `SELECT COALESCE(group_concat(r,'|'),'') FROM (SELECT gram||','||key||','||tier||','||impact||','||kind||','||year||','||undated||','||band AS r FROM `+
		table+` ORDER BY gram,key)`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}
