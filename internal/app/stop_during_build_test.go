package app

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The server is stopped while a step of an update holds SQLite's only writer, and what
// people have just saved is only in memory. The step ends at once, however long it would
// have taken, and everything they saved is there after the next start.
func TestStopDuringALongBuildLosesNoSave(t *testing.T) {
	dir := t.TempDir()
	a := setupTestAppIn(t, dir, true, Options{}, nil)
	if store.DialectOf(a.db) != store.SQLite {
		t.Skip("PostgreSQL has no single writer")
	}
	ctx := t.Context()
	const viewer = 21
	if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,title,created_at,updated_at,active) VALUES(?,221,'v','V',0,0,1)`, viewer); err != nil {
		t.Fatal(err)
	}
	position, watched, rated := core.MovieKey(501), core.MovieKey(502), core.MovieKey(503)
	for _, key := range []core.RatingKey{position, watched, rated} {
		if err := a.catalog.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, Title: "Film", Released: time.Unix(1, 0), Runtime: 2 * time.Hour}, true); err != nil {
			t.Fatal(err)
		}
	}
	work, stop := context.WithCancel(ctx)
	a.watchStop.mu.Lock()
	a.watchStop.stopUpgrade = stop
	a.watchStop.mu.Unlock()
	holds, ended := make(chan struct{}), make(chan error, 1)
	store.SubmitOnlineWork(a.db, "a build without an end", func(ctx context.Context, tx *sql.Tx) (bool, error) {
		if _, err := tx.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
			return false, err
		}
		close(holds)
		var n int64
		err := tx.QueryRowContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT COUNT(*) FROM n`).Scan(&n)
		ended <- err
		return false, err
	})
	served := make(chan struct{})
	go func() { defer close(served); a.serveOnlineWork(work) }()
	<-holds
	if err := a.state.Progress(ctx, viewer, position, 40*time.Minute, 2*time.Hour, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Scrobble(ctx, viewer, watched); err != nil {
		t.Fatal(err)
	}
	if err := a.state.RateExact(ctx, viewer, rated, 9); err != nil {
		t.Fatal(err)
	}
	if n := a.state.PendingWatchWrites(); n != 3 {
		t.Fatalf("%d saves wait behind the build", n)
	}
	a.startWatchShutdown(true) // the first stop signal, with a service's ten seconds
	a.Close()
	<-served
	if err := <-ended; err == nil {
		t.Fatal("the endless build has ended")
	}
	if err := a.watchStop.err; err != nil {
		t.Fatalf("not everything was written: %v", err)
	}

	b := setupTestAppIn(t, dir, true, Options{}, nil)
	for key, saved := range map[core.RatingKey]func(core.WatchStatus) bool{
		position: func(s core.WatchStatus) bool { return s.ViewOffset == 40*time.Minute },
		watched:  func(s core.WatchStatus) bool { return s.ViewCount == 1 },
		rated:    func(s core.WatchStatus) bool { return s.UserRating == 9 },
	} {
		if status, err := b.state.Get(ctx, viewer, key); err != nil || !saved(status) {
			t.Errorf("after the next start %s is %+v, %v", key, status, err)
		}
	}
}
