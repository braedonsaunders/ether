package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func pendingFixture(t *testing.T) (*State, *sql.DB) {
	t.Helper()
	db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "watch.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(db, Options{PendingSQLite: true}), db
}

// Beside a sync on a slow disk the writer is held again and again, and a save itself
// takes its time. The queue keeps its place in the line and nothing of it is thrown
// away; what waited is written together, and a mark that comes meanwhile is
// answered at once.
func TestQueueKeepsItsPlaceBesideASync(t *testing.T) {
	ctx := t.Context()
	s, db := pendingFixture(t)
	defer s.Close(context.WithoutCancel(ctx))
	attempts := map[*sql.Tx]int{}
	s.SetJournalGate(func(attempt context.Context, tx *sql.Tx, _ int64) (int64, bool, error) {
		attempts[tx]++
		if len(attempts) == 1 {
			time.Sleep(400 * time.Millisecond) // longer than an attempt used to have for all
		}
		return 0, false, attempt.Err()
	})
	sync, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sync.Rollback()
	films := []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}
	for _, film := range films {
		if err := s.Progress(ctx, 1, film, 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	for !s.pending.standsInLine() {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(400 * time.Millisecond)
	if !s.pending.standsInLine() {
		t.Error("the worker has left the line")
	}
	seen := core.MovieKey(4)
	if err := s.ScrobbleTree(ctx, 1, seen, []core.RatingKey{seen}, true); err != nil {
		t.Fatal(err)
	}
	if !s.pending.has(progressKey{user: 1, key: seen}) {
		t.Error("a mark waited for the writer behind the worker")
	}
	if err := sync.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-s.WatchWritesIdle()
	// The first turn was asked for with the entries there were then.
	if len(attempts) > 2 {
		t.Errorf("%d transactions for %d entries that waited together", len(attempts), len(films)+1)
	}
	var stored, watched int
	if err := db.QueryRow(`SELECT COALESCE(SUM(view_offset_ns>0),0),COALESCE(SUM(view_count),0) FROM state_watch WHERE user_id=1`).Scan(&stored, &watched); err != nil || stored != 3 || watched != 1 {
		t.Fatalf("%d positions and %d marks stored, %v", stored, watched, err)
	}
}

// Where each entry takes long, they don't hold the writer until all are done: what is
// written stays written, and the rest gets in line again behind whoever waits.
func TestSlowEntriesLeaveTheWriterInBetween(t *testing.T) {
	ctx := t.Context()
	s, db := pendingFixture(t)
	defer s.Close(context.WithoutCancel(ctx))
	s.pending.hold = time.Millisecond
	turns := map[*sql.Tx]bool{}
	s.SetJournalGate(func(attempt context.Context, tx *sql.Tx, _ int64) (int64, bool, error) {
		turns[tx] = true
		time.Sleep(2 * time.Millisecond)
		return 0, false, attempt.Err()
	})
	sync, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sync.Rollback()
	const films = 8
	for film := range films {
		if err := s.Progress(ctx, 1, core.MovieKey(int64(film+1)), 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	if err := sync.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-s.WatchWritesIdle()
	var stored int
	if err := db.QueryRow(`SELECT COUNT(*) FROM state_watch WHERE user_id=1 AND view_offset_ns>0`).Scan(&stored); err != nil || stored != films || len(turns) != films {
		t.Fatalf("%d of %d positions stored in %d turns, %v", stored, films, len(turns), err)
	}
}

// One entry that cannot be written doesn't take the others with it.
func TestEntriesWrittenTogetherFailAlone(t *testing.T) {
	ctx := t.Context()
	s, db := pendingFixture(t)
	defer s.Close(context.WithoutCancel(ctx))
	refused := errors.New("not this viewer")
	s.SetJournalGate(func(_ context.Context, _ *sql.Tx, user int64) (int64, bool, error) {
		if user == 2 {
			return 0, false, refused
		}
		return 0, false, nil
	})
	sync, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for user := int64(1); user <= 3; user++ {
		if err := s.Progress(ctx, user, core.MovieKey(1), 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	if err := sync.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-s.WatchWritesIdle()
	var users string
	if err := db.QueryRow(`SELECT group_concat(user_id) FROM (SELECT user_id FROM state_watch ORDER BY user_id)`).Scan(&users); err != nil || users != "1,3" {
		t.Fatalf("stored for viewers %q, %v", users, err)
	}
}

// A server that stops does not wait for ever for a writer somebody holds, and the
// worker is gone when it closes the database.
func TestQueueGivesUpItsPlaceWhenTheServerStops(t *testing.T) {
	ctx := t.Context()
	s, db := pendingFixture(t)
	sync, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sync.Rollback()
	if err := s.Progress(ctx, 1, core.MovieKey(1), 20*time.Minute, time.Hour, "stopped"); err != nil {
		t.Fatal(err)
	}
	stop, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := s.pending.close(stop); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-s.pending.done:
	default:
		t.Fatal("the worker still waits for the database")
	}
}

// A stop that runs out of time while an entry is being written keeps them all.
func TestStopThatRunsOutOfTimeDropsNothing(t *testing.T) {
	s, _ := pendingFixture(t)
	var held atomic.Bool
	s.SetJournalGate(func(attempt context.Context, _ *sql.Tx, _ int64) (int64, bool, error) {
		held.Store(true)
		<-attempt.Done()
		return 0, false, errors.New("the transaction is gone") // whatever it says
	})
	for film := range 3 {
		if err := s.Progress(t.Context(), 1, core.MovieKey(int64(film+1)), 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	for !held.Load() {
		time.Sleep(time.Millisecond)
	}
	stop, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.pending.close(stop); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("close: %v", err)
	}
	// The worker is gone; the stop itself writes now.
	stop, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.pending.close(stop); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("close: %v", err)
	}
	if n := s.PendingWatchWrites(); n != 3 {
		t.Errorf("%d of 3 entries still wait", n)
	}
}

// Beside a removal from Continue Watching that waits for the writer, everything else
// the viewer saves is taken. It was refused for as long as the removal waited. One from
// the viewer's account waits; one that the viewer asks for is taken into the queue itself.
func TestRemovalFromContinueRefusesNoOtherSave(t *testing.T) {
	for _, account := range []bool{true, false} {
		t.Run(fmt.Sprint("from the account ", account), func(t *testing.T) { testRemovalRefusesNoOtherSave(t, account) })
	}
}

func testRemovalRefusesNoOtherSave(t *testing.T, account bool) {
	ctx := t.Context()
	s, db := pendingFixture(t)
	defer s.Close(context.WithoutCancel(ctx))
	removed, other, back := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	if err := s.HideContinue(ctx, 1, back); err != nil {
		t.Fatal(err)
	}
	watch := func(film core.RatingKey, minutes int) {
		t.Helper()
		if err := s.Progress(ctx, 1, film, time.Duration(minutes)*time.Minute, time.Hour, "stopped"); err != nil {
			t.Error(err)
		}
	}
	// What a title removed and then watched on is while nothing waits.
	free := core.MovieKey(6)
	watch(free, 20)
	if err := s.HideContinue(ctx, 1, free); err != nil {
		t.Fatal(err)
	}
	watch(free, 40)
	sync, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sync.Rollback()
	watch(removed, 20) // before it
	if err := s.RestoreContinue(ctx, 1, back); err != nil {
		t.Fatal(err)
	}
	// Watched on while its removal waits: then it stays. One that was taken into the queue
	// before counts as given before, as with a free writer.
	watchedOn := core.MovieKey(5)
	done := make(chan error, 3)
	for _, film := range []core.RatingKey{removed, back, watchedOn} {
		if account {
			go func() { done <- s.HideContinueAccount(ctx, 1, film) }()
		} else if err := s.HideContinue(ctx, 1, film); err != nil {
			t.Fatal(err)
		}
	}
	for asked := 0; account && asked < 3; {
		time.Sleep(time.Millisecond)
		s.pending.mu.Lock()
		asked = len(s.pending.turns)
		s.pending.mu.Unlock()
	}
	watch(watchedOn, 40)
	for range 20 {
		watch(other, 30)
		if err := s.ScrobbleTree(ctx, 1, core.MovieKey(4), []core.RatingKey{core.MovieKey(4)}, true); err != nil {
			t.Error(err)
		}
		if err := s.RateExact(ctx, 1, other, 8); err != nil {
			t.Error(err)
		}
	}
	if len(done) != 0 {
		t.Error("a removal didn't wait for the writer")
	}
	if err := sync.Rollback(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if !account {
			break
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if idle := s.WatchWritesIdle(); idle != nil {
		<-idle
	}
	hidden, err := s.ContinueHidden(ctx, 1, []core.RatingKey{removed, other, back, watchedOn, free})
	if err != nil || !hidden[removed] || !hidden[back] || hidden[other] || hidden[watchedOn] != (!account && hidden[free]) {
		t.Errorf("removed: %v, %v", hidden, err)
	}
	status, err := s.GetMany(ctx, 1, []core.RatingKey{removed, other, core.MovieKey(4)})
	if err != nil || status[removed].ViewOffset != 20*time.Minute || status[other].ViewOffset != 30*time.Minute || status[other].UserRating != 8 || status[core.MovieKey(4)].ViewCount != 20 {
		t.Errorf("stored: %+v, %v", status, err)
	}
}
