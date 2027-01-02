package app

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// previousTitleIndexes are the indexes of catalog_titles that v0.4.1 can put behind
// INDEXED BY, whole or from pieces, in a server that made its own exchange of title
// indexes and in one that never did. SQLite refuses a statement that names an index
// which is not there, and v0.4.1 never builds one again.
var previousTitleIndexes = strings.Fields(`
catalog_browse_mixed_year catalog_episode_number_asc catalog_episode_number_desc catalog_episode_show_title_desc
catalog_episode_title_index catalog_hero_recent catalog_plex_shelf_order catalog_season_added_desc
catalog_season_air_cursor catalog_season_number_asc catalog_season_number_desc catalog_season_premiere_desc
catalog_season_title_index catalog_titles_console_language_votes_page catalog_titles_console_year_title
catalog_titles_episode_aired catalog_titles_episode_counts catalog_titles_episode_date_asc
catalog_titles_episode_date_desc catalog_titles_episode_name_asc catalog_titles_episode_name_desc
catalog_titles_episode_recent catalog_titles_season_episode_aired catalog_titles_show catalog_titles_show_seasons
catalog_titles_type_browse_count catalog_titles_type_browse_sort catalog_titles_type_year catalog_titles_warm_queue
catalog_titles_browse_warm catalog_titles_console_pop_page catalog_titles_console_year_title_page
catalog_titles_type_browse_year`)

// exchangePreviousTitleIndexes is v0.4.1's own exchange, as its server makes it after
// the first start (internal/catalog/titleidx.go there).
const exchangePreviousTitleIndexes = `
CREATE INDEX catalog_titles_type_year ON catalog_titles(type, browsable, adult, year DESC, key);
CREATE INDEX catalog_titles_type_lang ON catalog_titles(type, browsable, adult, language, key);
CREATE INDEX catalog_titles_type_runtime ON catalog_titles(type, browsable, adult, runtime_sec, key);
CREATE INDEX catalog_titles_type_status ON catalog_titles(type, browsable, adult, status, key);
CREATE INDEX catalog_titles_console_year_title ON catalog_titles(type, browsable, adult, year DESC, sort_title ASC, key, rating, runtime_sec, language, vote_count, release_known, released_ts);
CREATE INDEX catalog_titles_warm_queue ON catalog_titles(popularity DESC, vote_count DESC) WHERE detail=0 AND browsable=1 AND adult=0;
CREATE INDEX catalog_titles_child_pop ON catalog_titles(type, browsable, popularity DESC) WHERE type IN ('season','episode');
DROP INDEX catalog_titles_type_browse_year;
DROP INDEX catalog_titles_type_browse_lang;
DROP INDEX catalog_titles_type_browse_runtime;
DROP INDEX catalog_titles_console_status;
DROP INDEX catalog_titles_console_year_title_page;
DROP INDEX catalog_titles_browse_warm;
DROP INDEX catalog_titles_type_browse_pop;
DROP INDEX catalog_titles_console_pop_page;
INSERT INTO catalog_meta(k,v) VALUES('title_indexes_swapped','1766500000');`

// A database keeps every index that v0.4.1 made in it, through the upgrade and the next
// start: v0.4.1 names many of them in its statements, and never builds one again. A table
// that the upgrade rebuilds keeps those. A new database gets none that Ether retired.
func TestUpgradeKeepsTheIndexesOfThePreviousRelease(t *testing.T) {
	for name, form := range map[string]struct{ exchanged, rebuilt bool }{
		"never exchanged": {}, "exchanged, rebuilt": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := releaseLibrary(t, "v0.4.1", 1)
			old, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ether.db"))
			if err != nil {
				t.Fatal(err)
			}
			if form.exchanged {
				if _, err := old.ExecContext(ctx, exchangePreviousTitleIndexes); err != nil {
					t.Fatal(err)
				}
			}
			before := retiredIndexesIn(t, ctx, old)
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if len(before) < 60 {
				t.Fatalf("only %d indexes of the previous release are retired", len(before))
			}
			for _, start := range []string{"the upgrade", "the next start"} {
				db := openAsServer(t, dir)
				if form.rebuilt {
					store.SwapEveryTable(ctx, db)
				}
				if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
					t.Fatal(err)
				}
				after := retiredIndexesIn(t, ctx, db)
				lost := 0
				for index := range before {
					switch {
					case after[index]:
					case form.rebuilt && !slices.Contains(previousTitleIndexes, index):
						lost++ // it went with the old table
					default:
						t.Errorf("%s dropped %s", start, index)
					}
				}
				if form.rebuilt && lost == 0 {
					t.Error("no table was rebuilt: every index is there")
				}
				for index := range after {
					if !before[index] {
						t.Errorf("%s built %s, which is retired", start, index)
					}
				}
				if missing, err := store.MissingIndexes(ctx, db); err != nil || len(missing) != 0 {
					t.Errorf("after %s a repair would build %v, %v", start, missing, err)
				}
				if status := store.OnlineUpgrade(ctx, db); status.Pending() {
					t.Errorf("after %s the upgrade isn't finished: %+v", start, status)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	db := openAsServer(t, t.TempDir())
	defer db.Close()
	if indexes := retiredIndexesIn(t, t.Context(), db); len(indexes) != 0 {
		t.Errorf("a new database has %v", indexes)
	}
}

func retiredIndexesIn(t *testing.T, ctx context.Context, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='index'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	names := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if store.IndexRetired(store.SQLite, name) {
			names[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}
