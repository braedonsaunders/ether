package app

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

// A server that comes from v0.4.0 has none of the history's indexes when it starts to listen.
// The history and the report say the same then as once they are built.
func TestHistoryFromV040BeforeItsIndexes(t *testing.T) {
	dir := releaseDatabase(t, "v0.4.0")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	// Three viewers, films seen and left, refused attempts and channels, one play an hour.
	if _, err := db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<600)
		INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,channel_name,started,updated,ended,bytes,watched_ms,duration_ms,completed,played,pictured,attempt_ms)
		SELECT CASE WHEN i%10=0 THEN 'refusal-' ELSE 'play-' END||i,1+i%3,1000000000000000+i%40,'viewer '||(i%3),'Title '||(i%40),'web','Browser '||(i%5),'directplay',
		CASE WHEN i%7=0 THEN 'News' ELSE '' END,
		unixepoch()-i*3600,unixepoch()-i*3600+1800,unixepoch()-i*3600+1800,CASE WHEN i%10=0 THEN 0 ELSE 1000+i END,CASE WHEN i%10=0 THEN 0 ELSE i%4*600000 END,
		7200000,i%2,1,CASE WHEN i%10=0 THEN 0 ELSE 1 END,CASE WHEN i%10=0 THEN 900 END FROM n`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openAsServer(t, dir)
	defer db.Close()
	indexes := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name LIKE 'stats_history_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	now, pages := time.Now(), map[string]string{}
	for _, path := range []string{
		"/history?days=365", "/history?days=365&include=totals", "/history?days=3&include=totals&user=2",
		"/history?days=365&include=totals&q=Title+3", "/history?days=365&include=totals&q=viewer+1", "/history?days=365&include=totals&q=Browser",
		"/history?days=365&include=totals&q=News", "/history?days=365&include=totals&q=nothing", "/history?include=year-range",
		"/summary?days=365", "/summary?days=3&user=2",
	} {
		pages[path] = ""
	}
	read := func(path string) string {
		t.Helper()
		service := stats.New(db, stats.Options{Now: func() time.Time { return now }})
		defer service.Close(t.Context())
		answer := httptest.NewRecorder()
		service.Handler().ServeHTTP(answer, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if answer.Code != http.StatusOK || answer.Body.Len() == 0 {
			t.Fatalf("%s: %d %s", path, answer.Code, answer.Body)
		}
		return answer.Body.String()
	}
	if n := indexes(); n != 0 {
		t.Errorf("%d of the history's indexes were built before the server listens", n)
	}
	for path := range pages {
		pages[path] = read(path)
	}
	if err := store.FinishUpgradeSnapshot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishOnlineUpgrade(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if n := indexes(); n != 12 {
		t.Errorf("%d of the history's indexes are there after the upgrade, want 12", n)
	}
	for path, before := range pages {
		if after := read(path); after != before {
			t.Errorf("%s before its indexes\n%.600s\nand after\n%.600s", path, before, after)
		}
	}
}
