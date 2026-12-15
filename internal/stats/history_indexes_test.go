package stats

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// historyRecordedV041 is the condition v0.4.1 built the History indexes with.
const historyRecordedV041 = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ` +
	`((start_failed=1 AND pictured=0) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0)) OR error<>''))`

func historyIndexes(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT name,sql FROM sqlite_master WHERE type='index' AND name LIKE 'stats_history_%' AND sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			t.Fatal(err)
		}
		out[name] = definition
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A database that ran v0.4.1 holds History indexes built from that release's
// condition. The upgrade must rebuild them, or SQLite rejects the page's query.
func TestHistoryIndexesRebuiltAfterUpgrade(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL has no INDEXED BY")
	}
	want := historyIndexes(t, db)
	rewound := 0
	for name, definition := range want {
		old := strings.Replace(definition, historyRecorded, historyRecordedV041, 1)
		if old == definition {
			continue
		}
		rewound++
		for _, statement := range []string{`DROP INDEX ` + name, old} {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	if rewound != 2+len(historyDimensions) {
		t.Fatalf("rewound %d indexes, want %d", rewound, 2+len(historyDimensions))
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,bytes,completed)
		VALUES('one',1,1,'viewer','Film','Web','Browser','directplay',?,?,10,1)`, time.Now().Unix()-60, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	s := New(db, Options{Logger: slog.New(slog.NewTextHandler(&logged, nil))})
	defer s.Close(ctx)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	paths := []string{"/history?days=30&include=totals", "/history?include=year-range", "/history?days=30&include=totals&q=film"}
	for _, path := range paths[:2] {
		if rec := get(path); rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s with v0.4.1 indexes: HTTP %d, want the failure this migration repairs", path, rec.Code)
		}
	}
	if !strings.Contains(logged.String(), "no query solution") {
		t.Errorf("the History failure was not logged: %s", logged.String())
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='stats' AND version=36`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if rec := get(path); rec.Code != http.StatusOK {
			t.Errorf("%s after the upgrade: HTTP %d %s", path, rec.Code, rec.Body)
		}
	}
	got := historyIndexes(t, db)
	for name, definition := range want {
		if got[name] != definition {
			t.Errorf("%s after the upgrade:\n got %s\nwant %s", name, got[name], definition)
		}
	}
}

// Installed databases keep the indexes they were given. If this fails, add a
// migration that runs rebuildHistoryRecordedIndexes, then update the text here.
func TestHistoryRecordedMatchesInstalledIndexes(t *testing.T) {
	const adapter = `(substr(client_protocol,1,7)='plugin:' AND bytes>0)`
	const installed = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ` +
		`((start_failed=1 AND pictured=0 AND NOT ` + adapter + `) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0 AND NOT ` + adapter + `)) OR error<>''))`
	if historyRecorded != installed {
		t.Fatalf("historyRecorded changed without rebuilding its indexes (last rebuilt by stats migration 36):\n got %s\nwant %s", historyRecorded, installed)
	}
	if want := `(attempt_ms IS NOT NULL AND id LIKE 'refusal-%')`; historyRefused != want {
		t.Fatalf("historyRefused changed without rebuilding its indexes:\n got %s\nwant %s", historyRefused, want)
	}
}
