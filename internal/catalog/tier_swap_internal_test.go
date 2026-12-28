package catalog

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every query pins an index through c.indexedBy, which resolves the name of a
// retired one and leaves out one that an upgrade has still to build.
func TestQueriesPinIndexesThroughIndexedBy(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`(?m)^[^/]*INDEXED BY ([a-z0-9_]+)`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range direct.FindAllStringSubmatch(string(src), -1) {
			t.Errorf("%s pins %s with a literal INDEXED BY; use c.indexedBy", f, m[1])
		}
	}
}

// While the tier migration copies, a repair leaves the indexes of catalog_titles
// alone (index_rules.go). One that somebody else builds is on the table that the
// copy replaces, and queries may name it at once. They find it afterwards.
func TestTierExchangeKeepsAnIndexBuiltMeanwhile(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL removes titles where they are")
	}
	show := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, Title: "Show", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	episode := core.Title{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Title: "One", Released: show.Released}
	if err := c.upsertMany(ctx, []core.Title{show, episode}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `DROP INDEX `+titleChildrenIndex); err != nil {
		t.Fatal(err)
	}
	c, err := New(c.db, nil, c.config(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	touched := newTierTouched()
	touched.add(show.Key)
	p := TierMigration{}
	if err := c.tierCopy(ctx, touched, &p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RepairMissingIndexes(ctx, c.db, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DrainOnlineWork(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	if c.indexedBy(titleChildrenIndex) != "" {
		t.Fatal("a repair built an index on the table that is about to go")
	}
	if _, err := c.db.ExecContext(ctx, titleIndexDDL); err != nil {
		t.Fatal(err)
	}
	if err := c.LoadTitleIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if c.indexedBy(titleChildrenIndex) == "" {
		t.Fatal("queries do not name the index that is there")
	}
	if err := c.swapTiers(ctx, touched, &p); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CountStoredEpisodes(ctx, core.Filter{EpisodeShowKey: show.Key}); err != nil || n != 1 {
		t.Fatalf("the show has %d episodes after the exchange, %v", n, err)
	}
	// A new rating reaches the episodes through the same index.
	show.ContentRating = "TV-14"
	if err := c.upsertMany(ctx, []core.Title{show}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	var ranks int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT content_rating_rank) FROM catalog_titles WHERE content_rating_rank<>0`).Scan(&ranks); err != nil || ranks != 1 {
		t.Fatalf("the show and its episode have %d ratings, %v", ranks, err)
	}
	// The copy that was given up goes behind the pages.
	if err := store.DrainOnlineWork(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE '%tierold%' OR name LIKE '%tierkeep%' OR name LIKE '%titles_keep%' OR name LIKE '%fts_keep%'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the exchange left %d objects behind, %v", left, err)
	}
}

// Where the old rows can't go now, because a copy of the whole file is written say, the
// migration waits and asks again: that is no failure. A stop ends the waiting.
func TestTierCleanupWaitsForItsMoment(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL removes titles where they are")
	}
	turn, wait := dropTierTurn, tierPutOffWait
	t.Cleanup(func() { dropTierTurn, tierPutOffWait = turn, wait })
	tierPutOffWait = time.Millisecond
	asked := 0
	dropTierTurn = func(ctx context.Context, db *sql.DB, tables ...string) (bool, error) {
		if asked++; asked == 1 {
			return false, store.ErrOnlinePutOff
		}
		return turn(ctx, db, tables...)
	}
	if err := c.tierCleanup(t.Context(), &TierMigration{}); err != nil || asked < 2 {
		t.Errorf("put off once: asked %d times, %v", asked, err)
	}
	if phase := c.getMeta(t.Context(), tierMetaPhase); phase != "orphans" {
		t.Errorf("the migration goes on with %q", phase)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	asked = 0
	dropTierTurn = func(context.Context, *sql.DB, ...string) (bool, error) {
		if asked++; asked == 20 {
			stop()
		}
		return false, store.ErrOnlinePutOff
	}
	if err := c.tierCleanup(ctx, &TierMigration{}); !errors.Is(err, context.Canceled) || asked != 20 {
		t.Errorf("put off always: asked %d times, %v", asked, err)
	}
}

// An upgrade that finds a tier migration half done ends it in a moment: no row goes before
// the server answers, nothing is waited for, and the titles are whole.
func TestAnUpgradeEndsATierMigrationAtOnce(t *testing.T) {
	for _, phase := range []string{"copy", "cleanup"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			c := newChunkTestCatalog(t)
			if store.DialectOf(c.db) != store.SQLite {
				t.Skip("PostgreSQL removes titles where they are")
			}
			titles := newSeriesList(30)
			if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
				t.Fatal(err)
			}
			indexes := func() (names string) {
				t.Helper()
				if err := c.db.QueryRowContext(ctx, `SELECT group_concat(name) FROM (SELECT name FROM sqlite_schema WHERE type='index' AND tbl_name='catalog_titles' ORDER BY name)`).Scan(&names); err != nil {
					t.Fatal(err)
				}
				return names
			}
			want := indexes()
			touched := newTierTouched()
			for _, title := range titles {
				touched.add(title.Key)
			}
			p := TierMigration{}
			if err := c.tierCopy(ctx, touched, &p); err != nil {
				t.Fatal(err)
			}
			left := map[string]string{"copy": tierKeepTable, "cleanup": tierOldTable}[phase]
			if phase == "cleanup" {
				if err := c.tierSwap(ctx, &p); err != nil {
					t.Fatal(err)
				}
			}
			var rows int
			if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+left).Scan(&rows); err != nil || rows == 0 {
				t.Fatalf("%s has %d rows, %v", left, rows, err)
			}
			for range 2 { // a start can end between, and the next does it again
				if err := settleTierSwap(ctx, c.db); err != nil {
					t.Fatal(err)
				}
			}
			var titlesNow, rowsNow int
			if err := c.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM catalog_titles),(SELECT COUNT(*) FROM `+left+`_swap_retired)`).Scan(&titlesNow, &rowsNow); err != nil || titlesNow != len(titles) || rowsNow != rows {
				t.Errorf("%d titles of %d, %d rows left over of %d, %v", titlesNow, len(titles), rowsNow, rows, err)
			}
			if got := indexes(); got != want {
				t.Errorf("the titles have the indexes\n%s\nwant\n%s", got, want)
			}
			if err := store.QueueRetiredSQLiteTables(ctx, c.db); err != nil {
				t.Fatal(err)
			}
			if err := store.DrainOnlineWork(ctx, c.db); err != nil {
				t.Fatal(err)
			}
			var parts int
			if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE '%tierold%' OR name LIKE '%tierkeep%' OR name LIKE '%titles_keep%' OR name LIKE '%fts_keep%' OR name LIKE '%\_swap%' ESCAPE '\'`).Scan(&parts); err != nil || parts != 0 {
				t.Errorf("%d parts are left behind the pages, %v", parts, err)
			}
		})
	}
}
