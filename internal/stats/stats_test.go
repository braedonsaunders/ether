package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/usenet"
)

func TestHistoryTimelineAggregation(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	p := &core.PlaySession{ID: "one", UserID: 7, Key: 99, Username: "Sam", TitleName: "<Movie>", StartedAt: now, BytesServed: 100 << 20, Client: core.ClientCaps{Platform: "iOS", DeviceName: "Phone"}}
	if err := svc.Record(ctx, p, false, ""); err != nil {
		t.Fatal(err)
	}
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing", Duration: time.Hour})
	now = now.Add(30 * time.Second)
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing"})
	svc.ObserveState(state.Event{Kind: state.EventCompleted, UserID: 7, Key: 99, At: now, Completed: true})
	p.BytesServed = 200 << 20
	now = now.Add(time.Second)
	if err := svc.Record(ctx, p, true, ""); err != nil {
		t.Fatal(err)
	}
	sum, err := svc.Summary(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Plays != 1 || sum.Bytes != 200<<20 || sum.WatchedMS != 30000 || sum.Completed != 1 || len(sum.Platforms) != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	h, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 10)
	if err != nil || len(h) != 1 || h[0].Ended == 0 || h[0].Device != "Phone" {
		t.Fatalf("history: %+v, %v", h, err)
	}
	r := httptest.NewRequest("GET", "/newsletter", nil)
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "&lt;Movie&gt;") {
		t.Fatalf("newsletter escaping: %d %s", w.Code, w.Body.String())
	}
}
func TestAmbiguousTimelineNotAttributed(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	s := New(db, Options{Now: func() time.Time { return now }})
	for _, id := range []string{"one", "two"} {
		if err := s.Record(ctx, &core.PlaySession{ID: id, UserID: 1, ClientID: id, Key: 1, StartedAt: now, BytesServed: 8 << 20}, false, ""); err != nil {
			t.Fatal(err)
		}
	}
	s.ObserveState(state.Event{Kind: state.EventCompleted, UserID: 1, Key: 1, Completed: true, At: now})
	v, err := s.Summary(ctx, now.Add(-time.Minute), now.Add(time.Minute), 1)
	if err != nil || v.Plays != 2 || v.Completed != 0 {
		t.Fatalf("ambiguous completion attributed: %+v %v", v, err)
	}
}
func TestProviderCounterDeltasAndIndexerOperations(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{})
	p := usenet.ProviderStats{ID: "primary", Bytes: 1000, Articles: 5, Misses: 2}
	for _, bytes := range []int64{1000, 1500, 500} {
		p.Bytes = bytes
		if err := s.SnapshotProviders(ctx, []usenet.ProviderStats{p}); err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	if err := db.QueryRow(`SELECT SUM(bytes) FROM stats_provider_days`).Scan(&n); err != nil || n != 2000 {
		t.Fatalf("reset delta got %d %v", n, err)
	}
	for _, spills := range []int64{3, 7} {
		p.Spillovers = spills
		if err := s.SnapshotProviders(ctx, []usenet.ProviderStats{p}); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/infrastructure", nil))
	if !strings.Contains(w.Body.String(), `"spillovers":7`) {
		t.Fatalf("spillovers not in provider usage: %s", w.Body.String())
	}
	if err := s.RecordIndexer(ctx, newznab.Event{Indexer: "ix", Kind: "search", Success: true, Duration: 100 * time.Millisecond, AverageAge: 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	usage, err := s.IndexerMonth(ctx)
	if err != nil || len(usage) != 1 || usage[0].Successes != 1 || usage[0].AgeSeconds != 86400 {
		t.Fatalf("indexer usage: %+v %v", usage, err)
	}
}
func TestInfrastructureIncludesDailySeriesAndPlayFailures(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	s := New(db, Options{Now: func() time.Time { return now }})
	if _, err := db.Exec(`INSERT INTO stats_provider_days(provider,day,bytes,articles,misses,errors) VALUES('primary','2026-10-18',100,4,1,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stats_indexer_days(indexer,day,searches,successes,grabs,latency_ms) VALUES('ix','2026-10-18',3,2,1,90)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, &core.PlaySession{ID: "play", UserID: 1, StartedAt: now, Failovers: 2}, true, "source failed"); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/infrastructure", nil))
	if w.Code != 200 {
		t.Fatalf("status %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, needle := range []string{`"providerDays"`, `"2026-10-18"`, `"indexerDays"`, `"failovers":2`, `"failedPlays":1`, `"monthPlays":1`} {
		if !strings.Contains(body, needle) {
			t.Fatalf("missing %s in %s", needle, body)
		}
	}
}

func TestEmptyStatsAndCostValidation(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/summary", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"daily":[]`) {
		t.Fatalf("empty response: %s", w.Body.String())
	}
	if err := s.SetCost(ctx, Cost{Kind: "provider", ID: "p", Monthly: -1, Currency: "USD"}); err == nil {
		t.Fatal("accepted negative price")
	}
}

func TestWeeklyNewsletterOptInAndDurableLedger(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 8, 0, 0, 0, time.UTC)
	calls := 0
	s := New(db, Options{Now: func() time.Time { return now }, Newsletter: func(ctx context.Context, html string) error {
		calls++
		if !strings.Contains(html, "Your Ether week") {
			t.Error("not HTML report")
		}
		return nil
	}})
	if err := s.MaybeNewsletter(ctx); err != nil || calls != 0 {
		t.Fatal("newsletter not opt-in", err)
	}
	if err := s.SaveNewsletter(ctx, NewsletterSettings{Enabled: true, Weekday: 1, Hour: 9}); err != nil {
		t.Fatal(err)
	}
	settings, err := s.NewsletterSettings(ctx)
	if err != nil || settings.NextDue != now.Add(time.Hour).Unix() {
		t.Fatalf("schedule: %+v %v", settings, err)
	}
	now = now.Add(2 * time.Hour)
	if err := s.MaybeNewsletter(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.MaybeNewsletter(ctx); err != nil {
		t.Fatal(err)
	}
	settings, err = s.NewsletterSettings(ctx)
	if calls != 1 || err != nil || settings.LastStatus != "queued" || settings.NextDue <= now.Unix() {
		t.Fatalf("calls %d settings %+v err %v", calls, settings, err)
	}
	s2 := New(db, Options{Now: func() time.Time { return now }, Newsletter: func(context.Context, string) error { calls++; return nil }})
	if err := s2.MaybeNewsletter(ctx); err != nil || calls != 1 {
		t.Fatalf("repeated after restart: %d %v", calls, err)
	}
}

func TestHistoricalImportDoesNotChangeActivePlaybackStats(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	key := core.MovieKey(99)
	if err := svc.Record(ctx, &core.PlaySession{ID: "active", UserID: 7, Key: key, StartedAt: now, BytesServed: 8 << 20}, false, ""); err != nil {
		t.Fatal(err)
	}
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: key, At: now, State: "playing", Duration: time.Hour})
	st := state.New(db, state.Options{Now: func() time.Time { return now }})
	st.Subscribe(svc.ObserveState)
	now = now.Add(15 * time.Second)
	if err := st.ImportTransaction(ctx, func(*sql.Tx) (state.ImportBatch, error) {
		return state.ImportBatch{Records: []state.ImportRecord{{UserID: 7, Key: key, Views: 1, ViewedAt: now.Add(-24 * time.Hour), Duration: 2 * time.Hour}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(15 * time.Second)
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: key, At: now, State: "playing", Duration: time.Hour})
	plays, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(plays) != 1 || plays[0].Completed || plays[0].WatchedMS != 30000 || plays[0].DurationMS != 3600000 {
		t.Fatalf("historical import changed active play: %+v", plays)
	}
}

func TestObserveStateUsesLivePlayIndex(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{
			sql:  `EXPLAIN QUERY PLAN SELECT id,completed,(SELECT COUNT(*) FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='') FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='' LIMIT 1`,
			args: []any{7, 99, 7, 99},
		},
		{
			sql:  `EXPLAIN QUERY PLAN UPDATE stats_plays SET timeline=? WHERE id=(SELECT id FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='') AND (SELECT COUNT(*) FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='')=1`,
			args: []any{1000, 7, 99, 7, 99},
		},
	} {
		rows, err := db.QueryContext(ctx, q.sql, q.args...)
		if err != nil {
			t.Fatal(err)
		}
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(details, "\n")
		if strings.Count(plan, "stats_plays_live") < 2 {
			t.Fatalf("ObserveState query did not use stats_plays_live for both subqueries:\n%s", plan)
		}
	}
}

func TestSnapshotProvidersSkipsZeroDeltaDays(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	s := New(db, Options{Now: func() time.Time { return now }})
	defer s.Close(ctx)

	provider := usenet.ProviderStats{ID: "primary"}
	sample := func(wantRows int, wantBytes int64) {
		t.Helper()
		if err := s.SnapshotProviders(ctx, []usenet.ProviderStats{provider}); err != nil {
			t.Fatal(err)
		}
		var rows int
		var bytes int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(bytes),0) FROM stats_provider_days`).Scan(&rows, &bytes); err != nil {
			t.Fatal(err)
		}
		if rows != wantRows || bytes != wantBytes {
			t.Fatalf("provider days: got %d rows and %d bytes, want %d rows and %d bytes", rows, bytes, wantRows, wantBytes)
		}
	}
	sample(0, 0)
	provider.Bytes = 100
	sample(1, 100)
	now = now.AddDate(0, 0, 1)
	sample(1, 100)
	provider.Bytes = 120
	sample(2, 120)
}

func TestSampleRefreshesSharedSnapshot(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	node := func(indexers []newznab.Remaining) *Service {
		s := New(db, Options{
			Now:      func() time.Time { return now },
			Indexers: func(context.Context) ([]newznab.Remaining, error) { return indexers, nil },
		})
		t.Cleanup(func() { s.Close(ctx) })
		return s
	}
	a := node([]newznab.Remaining{})
	b := node([]newznab.Remaining{{Indexer: "other"}})
	assertSnapshot := func(wantLen int) {
		t.Helper()
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/infrastructure", nil))
		var out struct {
			Snapshots map[string]struct {
				Data []newznab.Remaining
				At   int64
			}
		}
		if w.Code != 200 {
			t.Fatalf("infrastructure: %d %s", w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		got := out.Snapshots["indexers"]
		if got.Data == nil || len(got.Data) != wantLen || got.At != now.Unix() {
			t.Errorf("snapshot = %+v, want %d indexers at %d", got, wantLen, now.Unix())
		}
	}

	a.Sample(ctx)
	assertSnapshot(0)
	now = now.Add(30 * time.Second)
	a.Sample(ctx)
	assertSnapshot(0)
	now = now.Add(30 * time.Second)
	b.Sample(ctx)
	assertSnapshot(1)
	now = now.Add(30 * time.Second)
	a.Sample(ctx)
	assertSnapshot(0)

	// Unchanged data still refreshes, without assigning payload again.
	if store.DialectOf(db) == store.SQLite {
		if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_snapshot_payload_update
BEFORE UPDATE OF payload ON stats_snapshots BEGIN SELECT RAISE(ABORT, 'unexpected payload update'); END`); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(30 * time.Second)
	a.Sample(ctx)
	assertSnapshot(0)

	if err := a.snapshot(ctx, "indexers", []newznab.Remaining{}); err != nil {
		t.Fatalf("duplicate sample in the same second: %v", err)
	}
}
