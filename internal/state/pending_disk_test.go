package state

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// fullDisk is what SQLite answers when there is no more room.
func fullDisk(t *testing.T) error {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "small.db")+"?_pragma=max_page_count(4)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE TABLE a AS SELECT randomblob(100000) AS b`)
	if !store.IsDiskFailure(err) {
		t.Fatalf("a full disk is %v", err)
	}
	return err
}

// A mark that was accepted before the disk filled up is saved once there is room.
// Those after it fail for the app to see. Playback goes on.
func TestMarksOnAFullDiskAreNeverLostInSilence(t *testing.T) {
	full := fullDisk(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := New(store.OpenTest(t), Options{PendingSQLite: true})
		defer s.Close(context.Background())
		var refuse atomic.Bool
		refuse.Store(true)
		s.SetJournalGate(func(context.Context, *sql.Tx, int64) (int64, bool, error) {
			if refuse.Load() {
				return 0, false, full
			}
			return 0, false, nil
		})
		saved := func(key core.RatingKey) (count int, offset time.Duration) {
			t.Helper()
			var ns int64
			err := s.db.QueryRowContext(ctx, `SELECT view_count, view_offset_ns FROM state_watch WHERE user_id=1 AND rating_key=?`, key).Scan(&count, &ns)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			return count, time.Duration(ns)
		}
		first, second, playing := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
		if err := s.Scrobble(ctx, 1, first); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if err := s.Scrobble(ctx, 1, second); !store.IsDiskFailure(err) {
			t.Errorf("watched on a full disk: %v", err)
		}
		if err := s.Unscrobble(ctx, 1, second); !store.IsDiskFailure(err) {
			t.Errorf("unwatched on a full disk: %v", err)
		}
		if err := s.ScrobbleTree(ctx, 1, second, []core.RatingKey{second}, true); !store.IsDiskFailure(err) {
			t.Errorf("watched from Plex on a full disk: %v", err)
		}
		if err := s.Progress(ctx, 1, playing, 30*time.Minute, time.Hour, "playing"); err != nil {
			t.Errorf("progress on a full disk: %v", err)
		}
		time.Sleep(time.Minute)
		if ws, err := s.Get(ctx, 1, first); err != nil || ws.ViewCount != 1 {
			t.Errorf("the accepted mark is shown as %+v, %v", ws, err)
		}

		refuse.Store(false)
		time.Sleep(pendingDiskRetry + time.Second)
		if n, _ := saved(first); n != 1 {
			t.Errorf("the accepted mark was saved %d times", n)
		}
		if _, at := saved(playing); at != 30*time.Minute {
			t.Errorf("progress saved at %v", at)
		}
		if n, _ := saved(second); n != 0 {
			t.Error("a mark that failed was saved")
		}
		if err := s.Scrobble(ctx, 1, second); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if n, _ := saved(second); n != 1 {
			t.Error("a mark with room again was not saved")
		}

		// Room again: a mark written directly takes along the one of its title that waits.
		refuse.Store(true)
		if err := s.Scrobble(ctx, 1, first); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		refuse.Store(false)
		if err := s.Unscrobble(ctx, 1, first); err != nil {
			t.Fatal(err)
		}
		if n, _ := saved(first); n != 0 {
			t.Error("the older mark came back over the newer one")
		}
		time.Sleep(pendingDiskRetry + time.Second)
		if s.pending.diskRefuses() {
			t.Error("the disk is still taken for full")
		}
	})
}
