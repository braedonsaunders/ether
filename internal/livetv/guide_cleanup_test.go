package livetv

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func guideCleanupFixture(t *testing.T, now func() time.Time) (*Service, func(string) int) {
	t.Helper()
	db := store.OpenTest(t)
	s := testService(t, Options{DB: db, Now: now})
	return s, func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
}

// waitGuideCleanup returns when no old guide is left.
func waitGuideCleanup(t *testing.T, s *Service) {
	t.Helper()
	for old := 1; old != 0; time.Sleep(time.Millisecond) {
		if err := s.o.DB.QueryRowContext(t.Context(), oldGuides).Scan(&old); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	storedProgrammes = `SELECT COUNT(*) FROM livetv_programmes`
	oldGuides        = `SELECT COUNT(*) FROM livetv_guide_generations WHERE active=0`
)

// Refresh after refresh of a large guide stores one guide, also when one is cut
// off in the middle and when a source goes. Runs on PostgreSQL too with
// ETHER_TEST_POSTGRES set.
func TestGuideRefreshesKeepOneGuide(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	s, count := guideCleanupFixture(t, nil)
	refresh := func(ctx context.Context, id string, round int) error {
		m3u, xml := bigGuide(base.Add(time.Duration(round)*time.Minute), 3, 60, func(int, int) string { return "TV-G" })
		_, err := s.ImportSource(ctx, Source{ID: id, Name: id, Playlist: m3u, Guide: xml})
		return err
	}
	const guide = 3 * 60
	if err := refresh(t.Context(), "other", 0); err != nil {
		t.Fatal(err)
	}
	for round := range 10 {
		if round == 5 {
			// A refresh that stops after its first rows leaves them behind.
			ctx, cancel := context.WithCancel(t.Context())
			g := XMLGuide{}
			for i := range 3 * guideImportBatch {
				at := base.Add(time.Duration(i) * time.Minute)
				g.Programmes = append(g.Programmes, Programme{ChannelID: "ch0", Start: at, End: at.Add(time.Minute)})
			}
			plan, err := planProgrammes(g.Programmes)
			if err != nil {
				t.Fatal(err)
			}
			if store.DialectOf(s.o.DB) == store.SQLite {
				if _, err := s.prepareGuideGeneration(ctx, Source{ID: "big", UpdatedAt: base}, plan, g, nil, func(int) { cancel() }); err == nil {
					t.Fatal("the refresh was not cut off")
				}
				if n := count(oldGuides); n == 0 {
					t.Fatal("the cut-off refresh left nothing to remove")
				}
			}
			cancel()
		}
		if err := refresh(t.Context(), "big", round); err != nil {
			t.Fatal(err)
		}
		if n := count(oldGuides); n > 1 {
			t.Fatalf("refresh %d left %d old guides", round+1, n)
		}
	}
	waitGuideCleanup(t, s)
	if n, old := count(storedProgrammes), count(oldGuides); n != 2*guide || old != 0 {
		t.Fatalf("%d programmes and %d old guides stored, want %d and none", n, old, 2*guide)
	}
	// Without its last source Live TV is off, and its guide goes all the same.
	for left, id := range []string{"big", "other"} {
		if err := s.DeleteSource(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		waitGuideCleanup(t, s)
		if n, want := count(storedProgrammes), (1-left)*guide; n != want {
			t.Fatalf("%d programmes stored after source %q went, want %d", n, id, want)
		}
	}
}

// A server that already stores several old guides removes them all by itself, a
// due refresh waits for that without counting as failed while a day of guide is
// left, and goes on when less is left.
func TestSeveralOldGuidesAreRemoved(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	var later atomic.Int64
	s, count := guideCleanupFixture(t, func() time.Time { return now.Add(time.Duration(later.Load())) })
	if store.DialectOf(s.o.DB) != store.SQLite {
		t.Skip("PostgreSQL stores no old guides")
	}
	const channels, each = 3, 60 // 30 hours
	m3u, xml := bigGuide(now, channels, each, func(int, int) string { return "TV-G" })
	if _, err := s.ImportSource(t.Context(), Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}); err != nil {
		t.Fatal(err)
	}
	waitGuideCleanup(t, s)

	release, err := s.acquireRefresh(t.Context(), "big") // holds the background pass
	if err != nil {
		t.Fatal(err)
	}
	storage := `(SELECT storage_id FROM livetv_guide_generations WHERE source_id='big' AND active=1)`
	for _, old := range []string{"old-1", "old-2", "old-3"} {
		for _, q := range []string{
			`INSERT INTO livetv_guide_generations(storage_id,source_id,active) VALUES('` + old + `','big',0)`,
			`INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data)
				SELECT '` + old + `',channel_id,start_ms,end_ms,data FROM livetv_programmes WHERE source_id=` + storage,
		} {
			if _, err := s.o.DB.ExecContext(t.Context(), q); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := count(storedProgrammes); n != 4*channels*each {
		t.Fatalf("%d programmes stored", n)
	}
	if !s.waitForGuideCleanup(t.Context(), "big") {
		t.Fatal("a refresh did not wait with a day of guide left")
	}
	srcs := []Source{{ID: "big", PlaylistURL: "https://owner.invalid/list.m3u", RefreshHours: 1, UpdatedAt: now.Add(-48 * time.Hour)}}
	if err := s.planRefresh(t.Context(), srcs); err != nil {
		t.Fatal(err)
	}
	if next := srcs[0].NextRefresh; next == nil || next.Before(now.Add(guideWaitRetry)) {
		t.Fatalf("next refresh %v, want it after the wait", next)
	}
	if src, err := s.storedSourceByID(t.Context(), "big"); err != nil || src.LastError != "" || src.RefreshFailures != 0 {
		t.Fatalf("waiting counted as a failure: %q, %d, %v", src.LastError, src.RefreshFailures, err)
	}
	later.Store(int64(8 * time.Hour))
	if s.waitForGuideCleanup(t.Context(), "big") {
		t.Fatal("a refresh waited with less than a day of guide left")
	}

	release()
	s.startGuideCleanup()
	waitGuideCleanup(t, s)
	if n, old := count(storedProgrammes), count(oldGuides); n != channels*each || old != 0 {
		t.Fatalf("%d programmes and %d old guides left, want %d and none", n, old, channels*each)
	}
	if n := count(`SELECT COUNT(*) FROM livetv_active_programmes WHERE source_id='big'`); n != channels*each {
		t.Fatalf("the guide shows %d programmes, want %d", n, channels*each)
	}
}

// A guide whose removal a restart cut off goes after the next start, also when
// no channel is left.
func TestOldGuideIsRemovedAfterRestart(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL stores no old guides")
	}
	for _, q := range []string{
		`INSERT INTO livetv_guide_generations(storage_id,source_id,active) VALUES('old','gone',0)`,
		`INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data) VALUES('old','ch',1,2,'{}')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	waitGuideCleanup(t, testService(t, Options{DB: db}))
	var n int
	if err := db.QueryRowContext(t.Context(), storedProgrammes).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d programmes left, %v", n, err)
	}
}

// A copy, backup or check that keeps the write-ahead log over its budget holds
// a large import up only for its allowance.
func TestGuideImportGoesOnWhileTheLogIsHeld(t *testing.T) {
	ctx := store.WithSQLiteBackgroundWriter(t.Context())
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer store.BeginLongRead(db, "test")()
	reader, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var n int
	if err := reader.QueryRowContext(ctx, storedProgrammes).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE test_log AS SELECT zeroblob(80*1024*1024) AS filler`); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if store.WaitWALBudget(short, db) == nil {
		t.Fatal("the log is not held")
	}
	rows := make([]int64, 3*guideImportBatch)
	for i := range rows {
		rows[i] = int64(i)
	}
	logWait := 20 * time.Millisecond
	if err := stageGuideImportRows(ctx, db, rows, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data) VALUES `, "(?,?,?,?,?)", &logWait,
		func(args []any, at int64) []any { return append(args, "new", "ch", at, at+1, "{}") }, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, storedProgrammes).Scan(&n); err != nil || n != len(rows) {
		t.Fatalf("%d of %d programmes stored, %v", n, len(rows), err)
	}
	if logWait > 0 {
		t.Fatal("the import did not wait for the log at all")
	}
}
