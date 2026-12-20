package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The upgrade guardrail.
//
// A release must start listening in the same time on a library of any size.
// These tests take a database as the previous release, v0.4.2-beta.7, left
// it, at more than one library size, upgrade it the way a server opens it
// and hold the upgrade to three promises:
//
//   - Opening does the same work at every size. Work is counted in the
//     database pages each statement reads and in how often it runs, never
//     in time.
//   - What is left for after the server listens runs in chunks, and a chunk
//     changes no more rows on a larger library.
//   - The finished upgrade is the database an offline upgrade produces.
//
// A migration that reads or writes rows in proportion to a table before the
// server listens fails TestUpgradeWorkBeforeListeningIsConstant. Put that
// work in the chunks of a chunked migration after its first, or in a
// migration that only creates indexes; see store/online_upgrade.go.
//
// The fixture cannot hold every table, and it is a SQLite database, so the
// scripts of the upgrade are read as well, for SQLite and for PostgreSQL:
// TestUpgradeScriptsDoNoRowWorkBeforeListening fails for a statement that
// reads or writes the rows of a table, whatever that table holds here.
//
// The baseline in testdata/beta7-upgrade is the highest version of every
// component in the release (store.KnownMigrations at its tag). Record the
// next release the same way when users upgrade from it.

// One unit of library. Every count is larger than the largest run of rows a
// migration reads in one chunk, so the first chunk of each sees the same
// rows at every size.
const (
	guardMovies      = 1000
	guardShows       = 600
	guardEpisodes    = 2 // per show, in one season
	guardPluginItems = 3000
	guardProgrammes  = 800 // of the Live TV guide
)

// The same work may read a few more pages on a larger library: every lookup
// passes one more level of a deeper tree, and pages come off the free list
// in a different order. It may not read in proportion to it.
const (
	upgradeWorkFactor = 2
	upgradePageSlack  = 32
	upgradeRunSlack   = 8
	// Rows one chunk may change beyond twice what it changed on the
	// smaller library: items differ a little in what they hold.
	upgradeRowSlack = 64
)

// Statements that read a whole table, and a whole index, of the library.
// The guardrail has to notice them before it can vouch that an upgrade
// contains nothing like them.
var upgradeScanControls = []string{
	`SELECT COUNT(*) FROM catalog_titles WHERE summary<>''`,
	`SELECT COUNT(*) FROM catalog_titles`,
	`SELECT COUNT(*) FROM plugin_items WHERE summary<>'-'`,
	`SELECT COUNT(*) FROM plugin_items`,
	`SELECT COUNT(*) FROM livetv_programmes WHERE data<>''`,
}

func TestUpgradeWorkBeforeListeningIsConstant(t *testing.T) {
	small, smallControls := upgradeWorkBeforeListening(t, 1)
	large, largeControls := upgradeWorkBeforeListening(t, 10)
	for _, control := range upgradeScanControls {
		if !workFollowsSize(smallControls[control], largeControls[control]) {
			t.Errorf("the guardrail cannot see a scan: %q read %d pages on the small library and %d on one ten times its size; grow the fixture",
				control, smallControls[control].Pages, largeControls[control].Pages)
		}
	}
	t.Logf("before listening: %d pages in %d statements on the small library, %d pages in %d statements on one ten times its size",
		totalPages(small), len(small), totalPages(large), len(large))
	if grown := upgradeWorkGrowth(small, large); len(grown) != 0 {
		t.Fatalf("opening the database did more work on a larger library. Before the server listens an upgrade may change the schema "+
			"and nothing else; move this work to chunks that run afterwards (store/online_upgrade.go):\n%s", strings.Join(grown, "\n"))
	}
}

// Row work the upgrade from the baseline may do before the server listens,
// because the table it touches does not grow with the library: the
// migration, the table or index, and what the table holds a row for. A new
// entry is a decision that a server with millions of titles starts no
// slower for it.
var upgradeRowWorkAllowed = map[store.Dialect]map[string]string{
	store.SQLite: {
		"auth/18 auth_removed_plex_tokens":                  "a Plex sign-in that was removed",
		"episodeorder_home_positions/1 episodeorder_groups": "an episode order someone saved for a show",
		"keep/3 keep_jobs":                                  "a job of a kept title",
		"keep/3 keep_jobs_due":                              "a job of a kept title (its index)",
		"plex_shelf_generations/3 plex_shelf_generations":   "a published Plex shelf",
		"watchlist_home_page/1 watchlist_items":             "a watchlist entry",
	},
	store.Postgres: {
		"auth/18 auth_removed_plex_tokens":                         "a Plex sign-in that was removed",
		"catalog_section_hub_commit/2 catalog_section_hub_pending": "what a transaction that is still open has changed",
		"episodeorder_home_positions/1 episodeorder_groups":        "an episode order someone saved for a show",
		"keep/3 keep_jobs": "a job of a kept title",
		"plex_shelf_generations/3 plex_shelf_generations": "a published Plex shelf",
		"watchlist_home_page/1 watchlist_items":           "a watchlist entry",
	},
}

// Migrations of the upgrade from the baseline that run code before the
// server listens: the ones Go code applies, and the ones whose script runs a
// block of code or calls a function. Code cannot be read here, so each is
// listed with what it was read to do.
var upgradeCodedReviewed = map[store.Dialect]map[string]string{
	store.SQLite: {
		"arr_library_sources/1":             "reads the Arr connections and the libraries they fill",
		"catalog_child_rating_projection/2": "drops and creates triggers",
		"catalog_stored_search_lexicon/2":   "creates triggers",
		"localmedia_plex_parts/2":           "replaces a view",
		"pluginitems/88":                    "adds a column to plugin_kinds",
	},
	store.Postgres: {
		"arr_library_sources/1":           "reads the Arr connections and the libraries they fill",
		"catalog_stored_search_lexicon/1": "creates the search tables, their functions and their triggers",
		"catalog_stored_search_lexicon/3": "replaces functions and triggers, and creates two empty tables",
		"localmedia_plex_parts/2":         "replaces a view",
		"pluginitems/86":                  "adds a column with a constant default and empties a table this upgrade created",
		"pluginitems/88":                  "adds a column to plugin_kinds",
	},
}

func TestUpgradeScriptsDoNoRowWorkBeforeListening(t *testing.T) {
	ceiling := beta7Ceiling(t)
	t.Run("sqlite", func(t *testing.T) { checkUpgradeScripts(t, ceiling, store.SQLite) })
	t.Run("postgres", func(t *testing.T) { checkUpgradeScripts(t, ceiling, store.Postgres) })
}

// checkUpgradeScripts reads what one engine runs of every migration since
// the baseline before the server listens.
func checkUpgradeScripts(t *testing.T, ceiling map[string]int, dialect store.Dialect) {
	postgres := dialect == store.Postgres
	rowWork, coded := upgradeRowWorkAllowed[dialect], upgradeCodedReviewed[dialect]
	statements := func(m store.MigrationScript) []string {
		if postgres {
			return m.Postgres
		}
		return m.Statements
	}
	scripts := store.MigrationScripts(ceiling)
	reader := scriptReader{postgres: postgres, released: map[string]bool{}, created: map[string]bool{}}
	for _, m := range scripts {
		if m.Released {
			reader.baseline(statements(m))
		}
	}
	allowed, reviewed := map[string]bool{}, map[string]bool{}
	for _, m := range scripts {
		if m.Released {
			continue
		}
		name := fmt.Sprintf("%s/%d", m.Component, m.Version)
		// Chunks are held to TestOnlineBackfillChunksAreBounded, and what
		// an engine defers is finished after the server listens.
		later, code := m.Chunked || m.IndexOnly, m.Coded
		if postgres {
			later, code = m.PostgresDeferred, m.PostgresCoded
		}
		if later {
			continue
		}
		review := func(what string) {
			if _, ok := coded[name]; !ok {
				t.Errorf("%s %s before the server listens, which this test cannot read. "+
					"Make it a chunked migration, or list it in upgradeCodedReviewed with what it reads", name, what)
			}
			reviewed[name] = true
		}
		if code {
			review("is applied by Go code")
			continue
		}
		for _, statement := range statements(m) {
			if scriptCode.MatchString(statement) {
				review("runs a block of code or calls a function")
				continue
			}
			why, touched := reader.rowWork(statement)
			if why == "" {
				continue
			}
			var unlisted []string
			for _, object := range touched {
				if _, ok := rowWork[name+" "+object]; ok {
					allowed[name+" "+object] = true
				} else {
					unlisted = append(unlisted, object)
				}
			}
			if len(touched) != 0 && len(unlisted) == 0 {
				continue
			}
			text := strings.Join(strings.Fields(statement), " ")
			if len(text) > 240 {
				text = text[:240] + " ..."
			}
			if len(unlisted) != 0 {
				why += " (" + strings.Join(unlisted, ", ") + ")"
			}
			t.Errorf("%s %s before the server listens:\n\t%s\n"+
				"Move the rows to the later chunks of a chunked migration (store/online_upgrade.go). "+
				"Only a table that does not grow with the library belongs in upgradeRowWorkAllowed.",
				name, why, text)
		}
	}
	for _, entry := range sortedKeys(rowWork) {
		if !allowed[entry] {
			t.Errorf("upgradeRowWorkAllowed lists %q, which no statement of the upgrade touches any more; remove it", entry)
		}
	}
	for _, name := range sortedKeys(coded) {
		if !reviewed[name] {
			t.Errorf("upgradeCodedReviewed lists %q, which is not a migration code applies in this upgrade; remove it", name)
		}
	}
}

func TestOnlineBackfillChunksAreBounded(t *testing.T) {
	small := finishedBackfills(t, 1)
	large := finishedBackfills(t, 2)
	var smallChunks, largeChunks int
	for _, name := range sortedKeys(large) {
		base, ok := small[name]
		if !ok {
			t.Errorf("%s ran only on the larger library", name)
			continue
		}
		grew := large[name]
		smallChunks += base.Chunks
		largeChunks += grew.Chunks
		t.Logf("%s: %d chunks of at most %d rows, then %d chunks of at most %d rows on twice the library",
			name, base.Chunks, base.MaxRows, grew.Chunks, grew.MaxRows)
		// A chunk holds the writer for as long as it has rows to change.
		if grew.MaxRows > upgradeWorkFactor*base.MaxRows+upgradeRowSlack {
			t.Errorf("%s: one chunk changed %d rows on the small library and %d on one twice its size; a chunk must not grow with the library",
				name, base.MaxRows, grew.MaxRows)
		}
	}
	// Twice the rows are twice the chunks, less what every upgrade does once
	// whatever the library holds.
	if 4*largeChunks < 5*smallChunks {
		t.Errorf("twice the library was upgraded in %d chunks instead of %d: the work went into larger chunks, not more of them",
			largeChunks, smallChunks)
	}
}

func TestOnlineUpgradeMatchesOfflineUpgrade(t *testing.T) {
	ctx := context.Background()
	onlineDir := beta7Library(t, 1)
	offlineDir := copyDatabase(t, onlineDir)

	online := openAsServer(t, onlineDir)
	defer online.Close()
	if !store.OnlineUpgrade(ctx, online).Pending() {
		t.Fatal("the upgrade left nothing for after listening; the fixture no longer exercises it")
	}
	if err := store.FinishOnlineUpgrade(ctx, online); err != nil {
		t.Fatalf("finish the online upgrade: %v", err)
	}
	if status := store.OnlineUpgrade(ctx, online); status.Pending() {
		t.Fatalf("the online upgrade stopped with %d of %d steps done", status.Done, status.Steps)
	}

	options := serverStoreOptions(false)
	options.DataDir, options.Logger = offlineDir, quietLog()
	offline, _, err := store.OpenWith(ctx, options)
	if err != nil {
		t.Fatalf("offline upgrade: %v", err)
	}
	defer offline.Close()

	// Every migration is recorded by both, and no cursor is left over for
	// a restart to continue from.
	const receipts = `SELECT component||'/'||version FROM schema_migrations ORDER BY component,version`
	onlineApplied, offlineApplied := strings.Fields(queryLines(t, online, receipts)), strings.Fields(queryLines(t, offline, receipts))
	for _, receipt := range offlineApplied {
		if !slices.Contains(onlineApplied, receipt) {
			t.Errorf("the online upgrade did not record %s", strings.TrimSuffix(receipt, "|"))
		}
	}
	for _, receipt := range onlineApplied {
		if !slices.Contains(offlineApplied, receipt) {
			t.Errorf("only the online upgrade recorded %s", strings.TrimSuffix(receipt, "|"))
		}
	}
	if cursors := queryLines(t, online, `SELECT component||'/'||version FROM schema_migration_progress ORDER BY component,version`); cursors != "" {
		t.Errorf("the finished online upgrade left cursors behind:\n%s", cursors)
	}

	onlineSchema, offlineSchema := upgradedSchema(t, online), upgradedSchema(t, offline)
	for _, name := range sortedKeys(offlineSchema) {
		if got, ok := onlineSchema[name]; !ok {
			t.Errorf("the online upgrade did not create %s", name)
		} else if got != offlineSchema[name] {
			t.Errorf("%s differs:\nonline  %s\noffline %s", name, got, offlineSchema[name])
		}
	}
	for _, name := range sortedKeys(onlineSchema) {
		if _, ok := offlineSchema[name]; !ok {
			t.Errorf("the online upgrade left %s behind", name)
		}
	}

	// What the backfills build is a function of the library alone, so both
	// upgrades must build the same rows.
	onlineRows, offlineRows := tableContents(t, online), tableContents(t, offline)
	for table, filled := range map[string]bool{
		"catalog_search_postings":          true,
		"catalog_search_frequency":         true,
		"catalog_search_spellings":         false,
		"catalog_search_franchise_members": false,
		"plugin_shelf_item_count":          true,
		"plugin_shelf_number_prefix_count": true,
		"plugin_projected_text_facts":      true,
		"plugin_title_genres":              false,
		"livetv_guide_buckets":             true,
		"livetv_catchup_ratings":           true,
	} {
		if filled && offlineRows[table] == "" {
			t.Errorf("the fixture gives %s nothing to build", table)
		}
		if onlineRows[table] != offlineRows[table] {
			t.Errorf("%s differs: %d rows after the online upgrade, %d after the offline one", table,
				lineCount(onlineRows[table]), lineCount(offlineRows[table]))
		}
	}
	const titles = `SELECT key,content_rating_rank,COALESCE(title_fold,''),COALESCE(original_title_fold,'') FROM catalog_titles ORDER BY key`
	if got, want := queryLines(t, online, titles), queryLines(t, offline, titles); got != want {
		t.Error("the ranks and folded titles of catalog_titles differ between the online and the offline upgrade")
	}
	var inherited int
	if err := offline.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE type='episode' AND content_rating_rank>0`).Scan(&inherited); err != nil {
		t.Fatal(err)
	}
	if inherited == 0 {
		t.Error("the fixture gives the rating projection nothing to build")
	}
}

// beta7Ceiling is the migration set of v0.4.2-beta.7: each component's
// highest version in that release, and none of a component added since.
func beta7Ceiling(t *testing.T) map[string]int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "beta7-upgrade", "ceiling.json"))
	if err != nil {
		t.Fatal(err)
	}
	var baseline struct {
		Release    string         `json:"release"`
		Migrations map[string]int `json:"migrations"`
	}
	if err := json.Unmarshal(raw, &baseline); err != nil {
		t.Fatal(err)
	}
	if baseline.Release != "v0.4.2-beta.7" || len(baseline.Migrations) == 0 {
		t.Fatalf("baseline is for %q with %d components", baseline.Release, len(baseline.Migrations))
	}
	known := store.KnownMigrations()
	ceiling := make(map[string]int, len(known))
	for component, version := range known {
		released := baseline.Migrations[component]
		if released > version {
			t.Fatalf("%s was at version %d in %s and stops at %d in this build", component, released, baseline.Release, version)
		}
		ceiling[component] = released
	}
	return ceiling
}

// beta7Library creates a database as v0.4.2-beta.7 left it, holding scale
// units of library, and returns a data directory with nothing else in it. A
// larger library holds every row of a smaller one, and the rest sort after
// them.
func beta7Library(t *testing.T, scale int) string {
	t.Helper()
	built := t.TempDir()
	ctx := context.Background()
	db, _, err := store.OpenWith(store.WithMigrationCeiling(ctx, beta7Ceiling(t)),
		store.Options{DataDir: built, Logger: quietLog(), DeferPlannerStats: true})
	if err != nil {
		t.Fatalf("create the beta 7 database: %v", err)
	}
	seedBeta7Library(t, db, scale)
	// Beta 7 gave every table complete planner statistics (planner_statistics/1).
	if _, err := db.ExecContext(ctx, `PRAGMA analysis_limit=0; ANALYZE;`); err != nil {
		db.Close()
		t.Fatalf("analyse the beta 7 database: %v", err)
	}
	if err := store.CheckpointFull(ctx, db); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return copyDatabase(t, built)
}

// copyDatabase copies the database file of a closed, checkpointed data
// directory into a new one.
func copyDatabase(t *testing.T, from string) string {
	t.Helper()
	image, err := os.ReadFile(filepath.Join(from, "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ether.db"), image, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func seedBeta7Library(t *testing.T, db *sql.DB, scale int) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	prepare := func(query string) *sql.Stmt {
		t.Helper()
		stmt, err := tx.PrepareContext(ctx, query)
		if err != nil {
			t.Fatalf("seed: %v\n%s", err, query)
		}
		return stmt
	}
	exec := func(stmt *sql.Stmt, args ...any) {
		t.Helper()
		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			t.Fatalf("seed: %v (%v)", err, args)
		}
	}
	// Beta 7 ranked every rating on the scale this build uses and said so.
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES('content_rating_ranked','3')
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	words := []string{"Harbor", "Lantern", "Meridian", "Orchard", "Quarry", "Sable", "Tundra", "Vesper", "Cinder", "Marrow", "Thistle"}
	ratings := []string{"", "G", "PG", "PG-13", "R", "TV-14", "TV-MA"}
	name := func(n int) (title, original string) {
		title = fmt.Sprintf("%s %s %d", words[n%len(words)], words[(n/len(words))%len(words)], n)
		original = title
		if n%7 == 0 {
			title = "Señor " + title
		}
		if n%9 == 0 {
			original = fmt.Sprintf("Élan %s Ærø %d", words[n%len(words)], n)
		}
		return title, original
	}

	title := prepare(`INSERT INTO catalog_titles
		(key,type,tmdb_id,show_key,show_tmdb,season,episode,title,original_title,sort_title,summary,year,released_ts,
		 content_rating,content_rating_rank,browsable,added_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	add := func(key core.RatingKey, kind string, tmdb int64, show core.RatingKey, showTMDB int64, season, episode, n int, rating string, browsable int) {
		text, original := name(n)
		exec(title, int64(key), kind, tmdb, int64(show), showTMDB, season, episode, text, original, strings.ToLower(text),
			"A "+kind+" called "+original+".", 1950+n%75, int64(315532800+n*86400),
			rating, int(contentrating.LevelOf(rating)), browsable, int64(1700000000+n))
	}
	for i := 1; i <= guardMovies*scale; i++ {
		add(core.MovieKey(int64(i)), "movie", int64(i), 0, 0, 0, 0, i, ratings[i%len(ratings)], 1)
	}
	// A server refreshes its planner statistics as its catalogue grows
	// (Catalog.RunPlannerStats). Without any, SQLite takes an index that
	// every episode shares to be as selective as a show's own, and the
	// triggers that keep a show's and a season's dates can read every aired
	// episode for each new title. The first shows tell the planner enough
	// to plan the rest as a server would.
	const statisticsAfterShows = 100
	for i := 1; i <= guardShows*scale; i++ {
		show := core.ShowKey(int64(i))
		add(show, "show", int64(i), 0, 0, 0, 0, i, ratings[i%len(ratings)], 1)
		// Beta 7 stored no rank on a season or an episode without a rating
		// of its own; the rating projection gives them their show's.
		add(core.SeasonKey(int64(i), 1), "season", 0, show, int64(i), 1, 0, i, "", 0)
		for e := 1; e <= guardEpisodes; e++ {
			add(core.EpisodeKey(int64(i), 1, e), "episode", 0, show, int64(i), 1, e, i*10+e, "", 0)
		}
		if i == statisticsAfterShows {
			if _, err := tx.ExecContext(ctx, `PRAGMA analysis_limit=0; ANALYZE catalog_titles;`); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
	}

	item := prepare(`INSERT INTO plugin_items
		(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,title,sort_title,year,released,rating_level,fields,
		 added_at,updated_at,seen_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	field := prepare(`INSERT INTO plugin_item_fields(item_ref,field,v_text,v_int,v_real) VALUES (?,?,?,?,0)`)
	member := prepare(`INSERT INTO plugin_item_members(item_ref,position,member_ref) VALUES (?,?,?)`)
	tally := prepare(`INSERT INTO plugin_facet_number_count(library_id,level,kind,field,bucket,cnt,search_label) VALUES (?,?,?,?,?,?,?)`)
	genres := []string{"Drama", "Comédie", "Mystery", "Western", "Noir", "Ciencia ficción", "Romance", "Thriller"}
	// Fixed-width ids keep the references in the order they were added.
	ref := func(n int) string { return string(core.NewItemRef("fixture", "film", fmt.Sprintf("%07d", n))) }
	const library = 7
	for n := 1; n <= guardPluginItems*scale; n++ {
		text, _ := name(n)
		first, second := genres[n%len(genres)], genres[(n+3)%len(genres)]
		fields, err := json.Marshal(map[string]any{"genres": []string{first, second}, "studio": "Studio " + words[n%len(words)]})
		if err != nil {
			t.Fatal(err)
		}
		added := int64(1700000000 + n)
		exec(item, ref(n), n, "fixture", "film", library, fmt.Sprintf("%07d", n), "movie", text, strings.ToLower(text),
			1950+n%75, int64(315532800+n*86400), n%5, string(fields), added, added, added)
		exec(field, ref(n), "genre", first, 0)
		exec(field, ref(n), "genre", second, 0)
		exec(field, ref(n), "runtime", "", 60+n%120)
		if n%3 == 0 {
			exec(member, ref(n), 0, ref(n-1))
			exec(member, ref(n), 1, ref(n-2))
		}
		exec(tally, library, "movie", "int", "budget", n, 1+n%3, strconv.Itoa(n))
	}

	// A Live TV guide. Its programmes are stored as a guide import writes
	// them: what a migration reads of one is in its data.
	programme := prepare(`INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data) VALUES (?,?,?,?,?)`)
	kinds := []string{"episode", "movie", ""}
	shelves := []string{"Sports", "News", "Kids", "Film", "Series", "Documentary"}
	const halfHour = 30 * 60 * 1000
	for n := 1; n <= guardProgrammes*scale; n++ {
		text, _ := name(n)
		data, err := json.Marshal(map[string]any{"item": map[string]any{
			"title": text, "mediaType": kinds[n%len(kinds)], "rating": ratings[n%len(ratings)],
			"genres": []string{shelves[n%len(shelves)], genres[n%len(genres)]},
		}})
		if err != nil {
			t.Fatal(err)
		}
		start := int64(1700000000000) + int64(n)*halfHour
		exec(programme, "guide", fmt.Sprintf("channel-%02d", n%40), start, start+halfHour, string(data))
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// openAsServer opens the database in dir with the options a server uses
// before it listens.
func openAsServer(t *testing.T, dir string) *sql.DB {
	t.Helper()
	options := serverStoreOptions(true)
	options.DataDir, options.Logger = dir, quietLog()
	db, _, err := store.OpenWith(context.Background(), options)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	return db
}

// upgradeWorkBeforeListening upgrades a beta 7 library of the given size as
// a server does and returns what each statement of the open cost, and what
// each control statement costs on the upgraded database.
func upgradeWorkBeforeListening(t *testing.T, scale int) (work, controls map[string]store.SQLiteStatementWork) {
	t.Helper()
	ctx := context.Background()
	dir := beta7Library(t, scale)
	path := filepath.Join(dir, "ether.db")
	stop := store.AccountSQLiteWork(path)
	defer stop()
	db := openAsServer(t, dir)
	defer db.Close()
	work = statementShapes(store.SQLiteWork(path))
	if len(work) == 0 || totalPages(work) == 0 {
		t.Fatalf("size %d: no work was counted while the database opened", scale)
	}
	if !store.OnlineUpgrade(ctx, db).Pending() {
		t.Fatalf("size %d: the upgrade left nothing for after listening; the fixture no longer exercises it", scale)
	}
	controls = make(map[string]store.SQLiteStatementWork, len(upgradeScanControls))
	for _, control := range upgradeScanControls {
		// The first run also pays for whatever its connection had not
		// loaded yet. Count the second.
		var before store.SQLiteStatementWork
		for range 2 {
			before = statementShapes(store.SQLiteWork(path))[statementShape(control)]
			var rows int64
			if err := db.QueryRowContext(ctx, control).Scan(&rows); err != nil {
				t.Fatalf("%s: %v", control, err)
			}
		}
		after := statementShapes(store.SQLiteWork(path))[statementShape(control)]
		controls[control] = store.SQLiteStatementWork{Runs: after.Runs - before.Runs, Pages: after.Pages - before.Pages}
	}
	// The copy of the database from before the upgrade keeps the file open
	// until it is written.
	if err := store.FinishUpgradeSnapshot(ctx, db); err != nil {
		t.Fatal(err)
	}
	return work, controls
}

// finishedBackfills upgrades a beta 7 library of the given size to the end
// and returns what each backfill did after the open.
func finishedBackfills(t *testing.T, scale int) map[string]store.OnlineBackfill {
	t.Helper()
	ctx := context.Background()
	db := openAsServer(t, beta7Library(t, scale))
	defer db.Close()
	if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
		t.Fatalf("size %d: finish the upgrade: %v", scale, err)
	}
	backfills := map[string]store.OnlineBackfill{}
	for _, backfill := range store.OnlineBackfills(ctx, db) {
		if !backfill.Finished {
			t.Errorf("size %d: %s did not finish", scale, backfill.Migration)
		}
		backfills[backfill.Migration] = backfill
	}
	if len(backfills) == 0 {
		t.Fatalf("size %d: the upgrade had no backfill; the fixture no longer exercises it", scale)
	}
	return backfills
}

var (
	scriptCreateTable = regexp.MustCompile(`(?is)^CREATE\s+(?:TEMP\s+|TEMPORARY\s+|UNLOGGED\s+)?(?:VIRTUAL\s+)?TABLE\s+(IF\s+NOT\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?\s*(AS\b)?`)
	scriptCreateIndex = regexp.MustCompile(`(?is)^CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?\s+ON\s+(?:ONLY\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?`)
	scriptSchemaOnly  = regexp.MustCompile(`(?is)^(CREATE\s+(TEMP\s+|TEMPORARY\s+)?(TRIGGER|VIEW)|DROP\s+(TRIGGER|VIEW)|PRAGMA)\b`)
	scriptDrop        = regexp.MustCompile(`(?is)^DROP\s+(?:TABLE|INDEX)\s+(?:IF\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?`)
	scriptAlter       = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?\s+(.*)$`)
	scriptRename      = regexp.MustCompile(`(?is)^RENAME\b(?:\s+TO\s+"?([A-Za-z_][A-Za-z_0-9]*)"?)?`)
	scriptAdd         = regexp.MustCompile(`(?is)^ADD\b`)
	scriptTested      = regexp.MustCompile(`(?is)\bCHECK\b|\bGENERATED\b|\bAS\s*\(`)
	scriptInsert      = regexp.MustCompile(`(?is)^(?:INSERT(?:\s+OR\s+[A-Za-z]+)?|REPLACE)\s+INTO\b`)
	scriptChange      = regexp.MustCompile(`(?is)^(?:UPDATE(?:\s+OR\s+[A-Za-z]+)?|DELETE\s+FROM)\s+(?:ONLY\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?`)
	scriptQuery       = regexp.MustCompile(`(?is)\b(SELECT|WITH)\b`)
	scriptReads       = regexp.MustCompile(`(?is)^(?:SELECT|WITH|VALUES|CREATE\s+MATERIALIZED\s+VIEW)\b`)
	scriptReadsAll    = regexp.MustCompile(`(?is)^(ANALYZE|REINDEX|VACUUM|CLUSTER|REFRESH)\b`)
	// A block of code, a procedure, and a query that calls a function: what
	// they run is not in the script.
	scriptCode = regexp.MustCompile(`(?is)^(?:DO|CALL)\b|^SELECT\b.*\(`)

	// The tables a statement reads follow these words. A name followed by a
	// bracket is a function.
	scriptSource = regexp.MustCompile(`(?is)\b(?:FROM|JOIN|USING|AS\s+TABLE)\s+(?:ONLY\s+|LATERAL\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?\s*(\()?`)
	// The table an UPDATE changes, wherever in a statement it stands.
	scriptUpdated = regexp.MustCompile(`(?is)\bUPDATE\s+(?:OR\s+[A-Za-z]+\s+)?(?:ONLY\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?(?:\s+(?:AS\s+)?[A-Za-z_][A-Za-z_0-9]*)?\s+SET\b`)
	// FROM inside these compares or cuts a value. It names no table.
	scriptValueFrom = regexp.MustCompile(`(?is)\bIS\s+(?:NOT\s+)?DISTINCT\s+FROM\b|\b(?:EXTRACT|SUBSTRING|TRIM|OVERLAY)\s*\([^()]*?\bFROM\b`)
	// The lists a statement names for itself with WITH.
	scriptListName = regexp.MustCompile(`(?is)(?:\bWITH\s+(?:RECURSIVE\s+)?|,\s*)"?([A-Za-z_][A-Za-z_0-9]*)"?\s*(?:\([^()]*\)\s*)?\bAS\s+(?:NOT\s+MATERIALIZED\s+|MATERIALIZED\s+)?\(`)
	// Tables joined with a comma: only the first follows FROM.
	scriptCommaJoin = regexp.MustCompile(`(?is)\bFROM\s+"?[A-Za-z_][A-Za-z_0-9]*"?(?:\s*\([^()]*\))?(?:\s+(?:AS\s+)?[A-Za-z_][A-Za-z_0-9]*)?\s*,\s*["(A-Za-z_]`)

	// PostgreSQL. A function runs when it is called, not when it is created,
	// and a table or an index that is dropped or emptied is unlinked whole.
	scriptSchemaOnlyPostgres = regexp.MustCompile(`(?is)^(?:CREATE\s+(?:OR\s+REPLACE\s+)?(?:TEMP\s+|TEMPORARY\s+)?(?:CONSTRAINT\s+)?(?:TRIGGER|VIEW|FUNCTION|PROCEDURE|SEQUENCE)|CREATE\s+EXTENSION|DROP\s+(?:TRIGGER|VIEW|FUNCTION|PROCEDURE|SEQUENCE|TABLE|INDEX)|ALTER\s+(?:SEQUENCE|VIEW|FUNCTION|PROCEDURE)|TRUNCATE|COMMENT)\b|^ALTER\s+INDEX\s+(?:IF\s+EXISTS\s+)?\S+\s+RENAME\b`)
	// A new column is written or checked on every row when it has a
	// constraint, is generated or numbered, or has a default that is not a
	// plain value.
	scriptTestedPostgres = regexp.MustCompile(`(?is)\bCHECK\b|\bGENERATED\b|\bREFERENCES\b|\bUNIQUE\b|\bPRIMARY\s+KEY\b|\bCONSTRAINT\b|\b(?:SMALL|BIG)?SERIAL\b`)
	scriptDefault        = regexp.MustCompile(`(?is)\bDEFAULT\b`)
	scriptPlainDefault   = regexp.MustCompile(`(?is)\bDEFAULT\s+(?:[-+]?[0-9]+(?:\.[0-9]+)?|'(?:[^']|'')*'|TRUE|FALSE|NULL)(?:::[A-Za-z_][A-Za-z_0-9]*)?(?:\s|$)`)
	// Changes to a table that touch its description and none of its rows.
	scriptAlterFreePostgres = regexp.MustCompile(`(?is)^(?:DROP\s+(?:COLUMN|CONSTRAINT)\b|ALTER\s+(?:COLUMN\s+)?"?[A-Za-z_][A-Za-z_0-9]*"?\s+(?:SET\s+DEFAULT|DROP\s+DEFAULT|DROP\s+NOT\s+NULL)\b|(?:ENABLE|DISABLE)\s+TRIGGER\b)`)
)

// scriptReader reads the statements one engine runs for an upgrade, in the
// order it runs them, as text. That follows every way a migration has been
// written here; a statement it cannot follow fails the test.
type scriptReader struct {
	postgres bool
	// released holds the tables the scripts of the baseline created.
	released map[string]bool
	// created collects the tables and indexes the upgrade's own statements
	// create. They hold nothing when a later statement of it reads them.
	created map[string]bool
}

// baseline notes the tables that statements of the baseline created.
func (r *scriptReader) baseline(statements []string) {
	for _, statement := range statements {
		s := strings.Join(strings.Fields(statement), " ")
		if match := scriptCreateTable.FindStringSubmatch(s); match != nil {
			r.released[strings.ToLower(match[2])] = true
		} else if match := scriptAlter.FindStringSubmatch(s); match != nil {
			if renamed := scriptRename.FindStringSubmatch(match[2]); renamed != nil && renamed[1] != "" {
				r.released[strings.ToLower(renamed[1])] = true
			}
		}
	}
}

// rowWork reports what a top-level statement of a migration script does to
// the rows of tables that existed before the upgrade, "" when it touches
// none, and names those tables.
func (r *scriptReader) rowWork(statement string) (why string, touched []string) {
	s := strings.Join(strings.Fields(statement), " ")
	existing := func(names ...string) []string {
		var out []string
		for _, name := range names {
			if name = strings.ToLower(name); !r.created[name] && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
		return out
	}
	queried := scriptValueFrom.ReplaceAllString(s, " ")
	// The tables the statement reads or updates, without the lists it names
	// itself.
	read := func() []string {
		listed := map[string]bool{}
		for _, match := range scriptListName.FindAllStringSubmatch(queried, -1) {
			listed[strings.ToLower(match[1])] = true
		}
		var names []string
		for _, match := range scriptSource.FindAllStringSubmatch(queried, -1) {
			if match[2] == "" && !listed[strings.ToLower(match[1])] {
				names = append(names, match[1])
			}
		}
		for _, match := range scriptUpdated.FindAllStringSubmatch(queried, -1) {
			names = append(names, match[1])
		}
		return names
	}
	schemaOnly := scriptSchemaOnly
	if r.postgres {
		schemaOnly = scriptSchemaOnlyPostgres
	}
	switch {
	case schemaOnly.MatchString(s):
		return "", nil
	case scriptCommaJoin.MatchString(queried):
		return "joins tables with a comma, which this test cannot follow (write JOIN)", nil
	case scriptCreateTable.MatchString(s):
		match := scriptCreateTable.FindStringSubmatch(s)
		// IF NOT EXISTS leaves a table of the baseline as it is, rows and all.
		if name := strings.ToLower(match[2]); match[1] == "" || !r.released[name] {
			r.created[name] = true
		}
		if match[3] == "" {
			return "", nil
		}
		if touched = existing(read()...); len(touched) == 0 {
			return "", nil
		}
		return "creates a table from the rows of another", touched
	case scriptCreateIndex.MatchString(s):
		match := scriptCreateIndex.FindStringSubmatch(s)
		if touched = existing(match[2]); len(touched) == 0 {
			r.created[strings.ToLower(match[1])] = true
			return "", nil
		}
		return "builds an index over a table that holds rows", touched
	case scriptDrop.MatchString(s):
		// PostgreSQL never gets here: its drops are schema only.
		if touched = existing(scriptDrop.FindStringSubmatch(s)[1]); len(touched) == 0 {
			return "", nil
		}
		return "frees every page of a table or an index", touched
	case scriptAlter.MatchString(s):
		match := scriptAlter.FindStringSubmatch(s)
		if touched = existing(match[1]); len(touched) == 0 {
			return "", nil
		}
		for _, action := range alterActions(match[2]) {
			switch {
			case scriptRename.MatchString(action), r.postgres && scriptAlterFreePostgres.MatchString(action):
			case !scriptAdd.MatchString(action):
				return "rewrites or checks every row of a table", touched
			case r.addTouchesRows(action):
				return "adds a column that the database writes or tests on every row", touched
			}
		}
		return "", nil
	case scriptInsert.MatchString(s):
		if !scriptQuery.MatchString(s) {
			return "", nil
		}
		if touched = existing(read()...); len(touched) == 0 {
			return "", nil
		}
		return "writes rows that it reads from a table", touched
	case scriptChange.MatchString(s):
		// A query inside the change can read another table for every row.
		if touched = existing(append([]string{scriptChange.FindStringSubmatch(s)[1]}, read()...)...); len(touched) == 0 {
			return "", nil
		}
		return "changes the rows of a table, or reads them to change another", touched
	case scriptReadsAll.MatchString(s):
		return "reads every row of the database", nil
	case scriptReads.MatchString(s):
		if touched = existing(read()...); len(touched) == 0 {
			return "", nil
		}
		return "reads or changes the rows of a table", touched
	}
	return "runs a statement this test does not know", nil
}

// addTouchesRows reports whether the database writes or tests every row of
// a table for what one ADD of an ALTER TABLE adds to it.
func (r *scriptReader) addTouchesRows(action string) bool {
	if !r.postgres {
		return scriptTested.MatchString(action)
	}
	return scriptTestedPostgres.MatchString(action) ||
		len(scriptDefault.FindAllString(action, -1)) != len(scriptPlainDefault.FindAllString(action, -1))
}

// alterActions splits what an ALTER TABLE does at its top-level commas.
// PostgreSQL takes several actions in one statement.
func alterActions(change string) []string {
	var actions []string
	depth, quoted, start := 0, false, 0
	for i, c := range change {
		switch {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			actions = append(actions, strings.TrimSpace(change[start:i]))
			start = i + 1
		}
	}
	return append(actions, strings.TrimSpace(change[start:]))
}

var statementNumbers = regexp.MustCompile(`\d+`)

// statementShape is a statement without what differs between two runs of
// the same code: its layout and the numbers written into it.
func statementShape(query string) string {
	return statementNumbers.ReplaceAllString(strings.Join(strings.Fields(query), " "), "0")
}

func statementShapes(work map[string]store.SQLiteStatementWork) map[string]store.SQLiteStatementWork {
	shapes := make(map[string]store.SQLiteStatementWork, len(work))
	for query, cost := range work {
		shape := statementShape(query)
		total := shapes[shape]
		total.Runs += cost.Runs
		total.Pages += cost.Pages
		shapes[shape] = total
	}
	return shapes
}

func totalPages(work map[string]store.SQLiteStatementWork) int64 {
	var pages int64
	for _, cost := range work {
		pages += cost.Pages
	}
	return pages
}

// workFollowsSize reports whether large is more than the work small did on
// a smaller library, allowing for a deeper tree.
func workFollowsSize(small, large store.SQLiteStatementWork) bool {
	return large.Pages > upgradeWorkFactor*small.Pages+upgradePageSlack || large.Runs > upgradeWorkFactor*small.Runs+upgradeRunSlack
}

// upgradeWorkGrowth lists the statements whose work followed the size of
// the library, the largest growth first.
func upgradeWorkGrowth(small, large map[string]store.SQLiteStatementWork) []string {
	var grown []string
	for shape, cost := range large {
		if workFollowsSize(small[shape], cost) {
			grown = append(grown, shape)
		}
	}
	sort.Slice(grown, func(i, j int) bool {
		a, b := large[grown[i]].Pages-small[grown[i]].Pages, large[grown[j]].Pages-small[grown[j]].Pages
		if a != b {
			return a > b
		}
		return grown[i] < grown[j]
	})
	for i, shape := range grown {
		text := shape
		if len(text) > 300 {
			text = text[:300] + " ..."
		}
		grown[i] = fmt.Sprintf("pages %d -> %d, runs %d -> %d: %s",
			small[shape].Pages, large[shape].Pages, small[shape].Runs, large[shape].Runs, text)
	}
	return grown
}

var schemaSpace = regexp.MustCompile(`\s+`)

// upgradedSchema is every table, index, trigger and view by name. The
// statement is compared without its layout or its quoting: an index built
// after listening is created from the migration's statement rewritten so
// that it can run twice. SQLite's own statistics tables are left out.
func upgradedSchema(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT type,name,tbl_name,COALESCE(sql,'') FROM sqlite_schema WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	schema := map[string]string{}
	for rows.Next() {
		var kind, name, table, statement string
		if err := rows.Scan(&kind, &name, &table, &statement); err != nil {
			t.Fatal(err)
		}
		schema[kind+" "+name] = table + ": " + strings.ReplaceAll(schemaSpace.ReplaceAllString(statement, " "), `"`, "")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return schema
}

func queryLines(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if raw, ok := value.([]byte); ok {
				value = string(raw)
			}
			fmt.Fprintf(&out, "%v|", value)
		}
		out.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// lineCount is how many lines of tableContents a table has.
func lineCount(lines string) int {
	if lines == "" {
		return 0
	}
	return strings.Count(lines, "\n") + 1
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
