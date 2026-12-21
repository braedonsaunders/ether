package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// Starting fresh copies watch state out of the database, so it must not run
// while accepted changes are only in the watch journal.
func TestStartFreshRefusesUnwrittenWatchChanges(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	writeFiles(t, dir, map[string]string{"config.json": "{}"})
	writeFiles(t, filepath.Join(dir, "restored-1"), map[string]string{"config.json": "{}"})
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := state.New(db, state.Options{PendingSQLite: true})
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Scrobble(ctx, 1, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	// Long enough for the worker to give up its last attempt.
	expiring, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.Close(expiring); err == nil {
		t.Fatal("close drained past a held writer")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := PrepareStartFresh(ctx, dir, Pending{Staged: "restored-1", Kind: "start_fresh", Fresh: true}, ""); !errors.Is(err, state.ErrWatchWritesPending) {
		t.Fatalf("start fresh = %v, want pending watch changes", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "restored-1", "ether.db")); err == nil {
		t.Fatal("the replacement database was built anyway")
	}
}
