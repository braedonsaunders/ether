package state

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A playlist waits for the database's only writer. An app that gives up meanwhile leaves
// nothing behind: when it asks again there is one playlist and not two.
func TestAPlaylistThatWasGivenUpIsNotMade(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{PendingSQLite: true})
	defer s.Close(context.Background())
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	app, giveUp := context.WithCancel(store.WithPersonSave(ctx))
	time.AfterFunc(10*time.Millisecond, giveUp)
	if _, err := s.Playlists().Create(app, 1, "Weekend", []core.RatingKey{core.MovieKey(1)}); err == nil {
		t.Fatal("made while the writer is held")
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Playlists().Create(ctx, 1, "Weekend", []core.RatingKey{core.MovieKey(1)}); err != nil {
		t.Fatal(err)
	}
	all, err := s.Playlists().List(ctx, 1)
	if err != nil || len(all) != 1 {
		t.Errorf("%d playlists, %v, want one", len(all), err)
	}
}
