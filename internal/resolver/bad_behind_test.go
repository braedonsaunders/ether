package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A Play that finds a copy bad goes on with the next one at once, also while an index that is
// built holds the database's only writer. Nobody gets the bad one from then on, and it is
// stored as soon as the writer is free.
func TestPlayDoesNotWaitToStoreABadCopy(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir()) // others read beside the writer
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(nil, nil, db, testCfg(), Options{})
	defer s.Close()
	writer, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(t.Context(), `CREATE TABLE built(x)`); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkBadBehind(t.Context(), "copy", "invalid source on open"); err != nil {
		t.Fatalf("the Play waited for the writer: %v", err)
	}
	if !s.isBad("copy") {
		t.Error("the next Play gets the bad copy")
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := s.flushBookkeeping(t.Context()); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := db.QueryRowContext(t.Context(), `SELECT reason FROM resolver_bad WHERE release_id='copy'`).Scan(&reason); err != nil || reason != "invalid source on open" {
		t.Errorf("stored %q, %v", reason, err)
	}
}
