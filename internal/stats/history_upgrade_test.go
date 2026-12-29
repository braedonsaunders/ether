package stats

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistoryRepairsBetaPartialIndexes(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	start := now.Add(-6 * time.Hour).Unix()
	exec(`INSERT INTO auth_users(id,plex_id,username,created_at,updated_at)
		VALUES (1,1001,'Plex owner',1,1),(2,1002,'Plex friend',1,1),(3,NULL,'Local viewer',1,1)`)
	exec(`INSERT INTO identity_links(viewer_id,provider,subject,verified_at)
		VALUES (1,'plex','1001',1),(2,'plex','1002',1)`)
	exec(`INSERT INTO auth_tokens(token_hash,user_id,source,created_at) VALUES (?,1,'owner',1)`,
		auth.HashToken("test-owner-token"))
	exec(`WITH RECURSIVE plays(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM plays WHERE n<3639)
		INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms,ended)
		SELECT 'play-' || n,1+(n-1)%3,1+(n-1)%2395,
			CASE n%3 WHEN 1 THEN 'Plex owner' WHEN 2 THEN 'Plex friend' ELSE 'Local viewer' END,
			'Title ' || (1+(n-1)%2395),'web','Browser','directplay',?+n,?+n,1000,?+n FROM plays`, start, start, start)
	exec(`WITH RECURSIVE
		play(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM play WHERE n<3639),
		entry(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM entry WHERE n<87)
		INSERT INTO stats_play_timeline(play_id,seq,at_ms,entry_type,level,message)
		SELECT 'play-' || play.n,entry.n,(?+play.n)*1000+entry.n,'event','info','Playback event'
		FROM play CROSS JOIN entry WHERE entry.n<=86 OR play.n<=3628`, start)
	assertCount := func(table string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s count = %d, err = %v, want %d", table, got, err, want)
		}
	}
	assertCount("stats_history_labels", 2400)
	assertCount("stats_play_timeline", 316582)

	// A fresh beta.1 install stored this predicate under the same index names
	// and migration IDs that v0.4.1 used for the older predicate.
	const betaPredicate = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ((start_failed=1 AND pictured=0 AND NOT (substr(client_protocol,1,7)='plugin:' AND bytes>0)) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0 AND NOT (substr(client_protocol,1,7)='plugin:' AND bytes>0))) OR error<>''))`
	exec(`DELETE FROM schema_migrations WHERE component='stats' AND version=39 OR component='stats_history_indexes'`)
	names := []string{"stats_history_totals_by_start", "stats_history_totals_by_viewer"}
	for _, dim := range historyDimensions {
		names = append(names, "stats_history_search_"+dim.name)
	}
	indexSQL := func(name string) string {
		t.Helper()
		var definition string
		if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&definition); err != nil {
			t.Fatal(err)
		}
		return definition
	}
	for _, name := range names {
		betaSQL := strings.Replace(indexSQL(name), historyRecorded, betaPredicate, 1)
		if !strings.Contains(betaSQL, betaPredicate) {
			t.Fatalf("%s has no recorded History predicate", name)
		}
		exec(`DROP INDEX ` + name)
		exec(betaSQL)
	}
	assertHistoryPlannerError := func(predicate string) {
		t.Helper()
		var n int
		err := db.QueryRowContext(ctx, `SELECT count(*) FROM stats_plays INDEXED BY stats_history_totals_by_viewer WHERE `+predicate).Scan(&n)
		if err == nil || !strings.Contains(err.Error(), "no query solution") {
			t.Fatalf("stale partial index produced %v, want no query solution", err)
		}
	}
	assertHistoryPlannerError(historyRecorded)
	// Recreate the original upgrade direction as well: beta.1 SQL against the
	// index predicate installed on v0.4.1.
	exec(`DROP INDEX stats_history_totals_by_viewer`)
	exec(`CREATE INDEX stats_history_totals_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRecorded)
	assertHistoryPlannerError(betaPredicate)
	// Leave all six indexes in the beta.1 state for the migration check.
	definition := indexSQL("stats_history_totals_by_viewer")
	exec(`DROP INDEX stats_history_totals_by_viewer`)
	exec(strings.Replace(definition, historyRecorded, betaPredicate, 1))

	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	// Those of v0.4.1 are right and stay as they are.
	built := map[string]int64{}
	page := func(name string) (root int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT rootpage FROM sqlite_schema WHERE name=?`, name).Scan(&root); err != nil {
			t.Fatal(err)
		}
		return root
	}
	for _, name := range names {
		built[name] = page(name)
	}
	exec(`DELETE FROM schema_migrations WHERE component='stats' AND version=39 OR component='stats_history_indexes'`)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if page(name) != built[name] {
			t.Errorf("%s was built again", name)
		}
	}
	for _, name := range names {
		if !strings.HasSuffix(indexSQL(name), " WHERE "+historyRecorded) {
			t.Errorf("%s still has the wrong predicate after migration 39", name)
		}
	}
	// SQLite allows legacy values that cannot be decoded into the Go record.
	exec(`UPDATE stats_plays SET rating_key='invalid' WHERE id='play-3639'`)
	svc := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(func() {
		if err := svc.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	read := func(path string, out any) {
		t.Helper()
		reqCtx, queries := store.WithQueryStats(ctx)
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil).WithContext(reqCtx))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", path, w.Code, w.Body)
		}
		if queries.Writes() != 0 || queries.WriteTransactions() != 0 {
			t.Fatalf("%s: wrote to the database: %+v", path, queries.Statements())
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}

	// A SQLite writer in flight must not block History's read snapshot.
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	var all historyPage
	read("/history?days=30&user=&tz=-300&include=totals", &all)
	if len(all.Rows) != 499 || all.Rows[0].ID != "play-3638" ||
		all.Totals != (historyTotals{Plays: 3639, UniqueViewers: 3, WatchedMS: 3639000}) {
		t.Fatalf("page has %d rows and totals %+v", len(all.Rows), all.Totals)
	}
	var filtered historyPage
	read("/history?days=30&user=2&tz=-300&include=totals", &filtered)
	if len(filtered.Rows) != 500 || filtered.Totals != (historyTotals{Plays: 1213, UniqueViewers: 1, WatchedMS: 1213000}) {
		t.Fatalf("viewer page has %d rows and totals %+v", len(filtered.Rows), filtered.Totals)
	}
	var searched historyPage
	read("/history?days=30&q=plex&include=totals", &searched)
	if len(searched.Rows) != 500 || searched.Totals != (historyTotals{Plays: 2426, UniqueViewers: 2, WatchedMS: 2426000}) {
		t.Fatalf("search page has %d rows and totals %+v", len(searched.Rows), searched.Totals)
	}
	var span historyYearRange
	read("/history?include=year-range", &span)
	if span.OldestYear != 2026 || span.CurrentYear != 2026 {
		t.Fatalf("year range = %+v", span)
	}

	// While one of the indexes is being built the history says the same.
	_ = writer.Rollback()
	for _, name := range names {
		exec(`DROP INDEX ` + name)
	}
	svc.historyIndexesThere.Store(false)
	for path, want := range map[string]historyPage{
		"/history?days=30&user=&tz=-300&include=totals": all, "/history?days=30&user=2&tz=-300&include=totals": filtered, "/history?days=30&q=plex&include=totals": searched,
	} {
		var got historyPage
		if read(path, &got); len(got.Rows) != len(want.Rows) || got.Rows[0].ID != want.Rows[0].ID || got.Totals != want.Totals {
			t.Errorf("%s without the indexes: %d rows, totals %+v, want %d, %+v", path, len(got.Rows), got.Totals, len(want.Rows), want.Totals)
		}
	}
	var again historyYearRange
	if read("/history?include=year-range", &again); again != span {
		t.Errorf("year range without the indexes = %+v", again)
	}
}

// A play with a picture and no watched time may be one of an app that never
// tells a position. The upgrade from v0.4.1 changes nothing that was recorded
// of it, and History and the report count it as v0.4.1 did.
func TestUpgradeLeavesOldPlaysWithoutAPositionAlone(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	started := now.Add(-time.Hour).Unix()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, play := range []struct {
		id, protocol, outcome string
		buffered              int
	}{
		{"dlna", "dlna", "", 0},
		{"dlna-buffered", "dlna", `{"state":"succeeded","stage":"playback"}`, 5000},
		{"plex", "plex", `{"state":"succeeded","stage":"playback"}`, 0},
	} {
		exec(`INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,
				bytes,measured,played,pictured,buffer_ms,client_protocol,attempt_outcome)
				VALUES(?,?,?,'viewer','Title','tv','TV','directplay',?,?,?,4000000000,1,1,1,?,?,?)`,
			play.id, i+1, i+1, started+int64(i), started+3000, started+3000, play.buffered, play.protocol, play.outcome)
	}
	recorded := func() []string {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT id || '|' || error || '|' || start_failed || '|' || attempt_outcome || '|' || watched_ms FROM stats_plays ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := recorded()
	exec(`DELETE FROM schema_migrations WHERE component='stats' AND version IN (37,38,47) OR component IN ('` + legacyStallsBackfill + `','` + markedStallsBackfill + `')`)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if after := recorded(); !slices.Equal(after, before) {
		t.Fatalf("the upgrade changed old plays:\n got %q\nwant %q", after, before)
	}
	svc := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(func() { svc.Close(context.Background()) })
	since, until := now.Add(-24*time.Hour), now
	plays, err := svc.History(ctx, since, until, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, play := range plays {
		if play.FailedStart || play.Error != "" {
			t.Errorf("History shows %s as failed: %+v", play.ID, play)
		}
	}
	report, err := svc.Report(ctx, since, until, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(plays) != 3 || report.Plays != 3 || report.WatchedMS != 0 {
		t.Fatalf("History shows %d plays, the report %d with %d ms watched, want 3, 3 and 0", len(plays), report.Plays, report.WatchedMS)
	}
}

// The upgrade to the betas marked old plays as stalled. The mark goes from
// every play that ended before Ether judged that itself, and from no other.
func TestUpgradeTakesTheMarksOfTheBetasBack(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	const mark = `{"state":"failed","code":"picture_stalled_at_start","stage":"playback","detail":"The picture never moved past the start"}`
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	plays := []struct {
		id, problem, outcome string
		ended, buffered      int64
		keeps                bool
	}{
		{"old", stalledPictureReason, mark, stallsJudgedSince - 86400, 0, false},
		{"old-buffered", stalledPictureReason, mark, stallsJudgedSince - 1, 9000, false},
		{"judged", stalledPictureReason, mark, stallsJudgedSince, 9000, true},
		{"other-failure", "The file is gone", `{"state":"failed","stage":"playback","detail":"The file is gone"}`, stallsJudgedSince - 1, 0, true},
	}
	for _, play := range plays {
		exec(`INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,
			bytes,measured,played,pictured,start_failed,buffer_ms,error,attempt_outcome)
			VALUES(?,1,1,'viewer','Title','tv','TV','directplay',?,?,?,1000,1,1,1,1,?,?,?)`,
			play.id, play.ended-60, play.ended, play.ended, play.buffered, play.problem, play.outcome)
	}
	exec(`DELETE FROM schema_migrations WHERE component='stats' AND version=47 OR component='` + markedStallsBackfill + `'`)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, play := range plays {
		var problem, outcome string
		var failed int
		if err := db.QueryRowContext(ctx, `SELECT error,attempt_outcome,start_failed FROM stats_plays WHERE id=?`, play.id).Scan(&problem, &outcome, &failed); err != nil {
			t.Fatal(err)
		}
		if play.keeps && (problem != play.problem || outcome != play.outcome || failed != 1) ||
			!play.keeps && (problem != "" || outcome != `{"state":"succeeded","stage":"playback"}` || failed != 0) {
			t.Errorf("%s: error %q, outcome %s, failed %d", play.id, problem, outcome, failed)
		}
	}
}

// Installed databases keep their original partial indexes. Changing either
// predicate requires a new migration to rebuild its indexes.
func TestHistoryRecordedMatchesInstalledIndexes(t *testing.T) {
	const installedRecorded = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ` +
		`((start_failed=1 AND pictured=0) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0)) OR error<>''))`
	if historyRecorded != installedRecorded {
		t.Fatalf("historyRecorded changed without rebuilding its indexes (last rebuilt by stats migration 39):\n got %s\nwant %s", historyRecorded, installedRecorded)
	}
	const installedRefused = `(attempt_ms IS NOT NULL AND id LIKE 'refusal-%')`
	if historyRefused != installedRefused {
		t.Fatalf("historyRefused changed without rebuilding its indexes:\n got %s\nwant %s", historyRefused, installedRefused)
	}
}

// PostgreSQL keeps an index of the history that is right, and replaces one that still
// has the first betas' predicate.
func TestHistoryReplacesBetaIndexOnPostgres(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("SQLite's are in TestHistoryRepairsBetaPartialIndexes")
	}
	index := func(name string) (id int64, definition string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT CAST(to_regclass(?) AS oid),pg_get_indexdef(to_regclass(?))`, name, name).Scan(&id, &definition); err != nil {
			t.Fatal(err)
		}
		return id, definition
	}
	const stale, right = "stats_history_search_title", "stats_history_totals_by_start"
	kept, _ := index(right)
	_, want := index(stale)
	for _, query := range []string{
		`DROP INDEX ` + stale,
		`CREATE INDEX ` + stale + ` ON stats_plays(title,started DESC) WHERE client_protocol<>'plugin:' AND bytes>0`,
		`DELETE FROM schema_migrations WHERE component='stats_history_indexes'`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, got := index(stale); got != want {
		t.Errorf("the beta's index is\n%s\nwant\n%s", got, want)
	}
	if id, _ := index(right); id != kept {
		t.Error("an index that was right was built again")
	}
}
