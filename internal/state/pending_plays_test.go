package state

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// Of what waits to be stored only a play is one: a position, or a report of a player.
// Marks, edits of an item without a position and other lists aren't.
func TestPendingPlaysAreNoMarks(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{PendingSQLite: true})
	defer s.Close(context.Background())
	s.KeepList(core.FavoritesList, func(context.Context, *sql.Tx, int64, core.ListChange) error { return nil })
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	yes, zero, ten := true, time.Duration(0), 10*time.Minute
	key := func(n int) core.RatingKey { return core.EpisodeKey(1, 1, n) }
	patch := func(n int, p frontend.ItemPlaybackPatch) error {
		return s.PatchItemPlayback(ctx, 7, key(n), p, 45*time.Minute)
	}
	for n, err := range []error{
		s.Scrobble(ctx, 7, key(1)),
		patch(2, frontend.ItemPlaybackPatch{Played: &yes}),
		patch(3, frontend.ItemPlaybackPatch{Played: &yes, Position: &zero}),
		s.ChangeList(ctx, 7, core.FavoritesList, core.ListChange{Subject: "title/1", On: true, At: time.Now()}),
		patch(5, frontend.ItemPlaybackPatch{Position: &ten}),
		s.Progress(ctx, 7, key(6), ten, 45*time.Minute, "paused"),
		s.Progress(ctx, 7, key(7), ten, 45*time.Minute, "paused"),
		s.Scrobble(ctx, 7, key(7)), // marked after it was begun
	} {
		if err != nil {
			t.Fatalf("%d: %v", n, err)
		}
	}
	got := s.PendingPlays(7)
	slices.Sort(got)
	if want := []core.RatingKey{key(5), key(6), key(7)}; !slices.Equal(got, want) {
		t.Errorf("played: %v, want %v", got, want)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if idle := s.WatchWritesIdle(); idle != nil {
		<-idle
	}
	stored, err := s.GetMany(ctx, 7, []core.RatingKey{key(1), key(2), key(3), key(5), key(6), key(7)})
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]bool{1: false, 2: false, 3: false, 5: true, 6: true, 7: true} {
		if got := stored[key(n)]; got.WasPlayed() != want {
			t.Errorf("%d once stored: played %t, want %t: %+v", n, got.WasPlayed(), want, got)
		}
	}
}
