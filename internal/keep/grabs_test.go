package keep

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func departGrab(t *testing.T, db *sql.DB, g *Grab, indexer string, ids ...string) error {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	check(t, err)
	if err := g.Depart(t.Context(), tx, indexer, ids); err != nil {
		check(t, tx.Rollback())
		return err
	}
	return tx.Commit()
}

// A download leaves only from the server that leads, like any add.
func TestGrabLeadership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leader string // the cluster_leader node at epoch 2, "" for none
		view   func(*Store) *Store
		want   error
	}{
		{"solo", "", nil, nil},
		{"another server leads", "b", nil, ErrNotLeader},
		{"the leader without its epoch", "a", nil, ErrNotLeader},
		{"the leader", "a", func(s *Store) *Store { return s.AsLeader("a", 2) }, nil},
		{"an old epoch", "a", func(s *Store) *Store { return s.AsLeader("a", 1) }, ErrNotLeader},
		{"another server's view", "a", func(s *Store) *Store { return s.AsLeader("b", 2) }, ErrNotLeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, _ := newTestStore(t)
			if tc.leader != "" {
				must(db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,?,0)`, tc.leader))
			}
			if tc.view != nil {
				s = tc.view(s)
			}
			if err := departGrab(t, db, s.NewGrab(), "ix", "a"); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if _, err := s.LookupGrab(t.Context(), "ix", []string{"a"}); (err == nil) != (tc.want == nil) {
				t.Fatalf("receipt: %v", err)
			}
		})
	}
}

// One receipt covers all names of a release at one indexer, and one
// permission is one download.
func TestGrabReceipt(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	first := s.NewGrab()
	check(t, departGrab(t, db, first, "ix", "b", "", "a", "b"))
	for _, tc := range []struct {
		name string
		grab *Grab
		ix   string
		ids  []string
		want error
	}{
		{"the same permission for another release", first, "ix", []string{"c"}, errGrabUsed},
		{"one shared name", s.NewGrab(), "ix", []string{"c", "a"}, core.ErrKeepGrabbed},
		{"another release", s.NewGrab(), "ix", []string{"c"}, nil},
		{"another indexer", s.NewGrab(), "iy", []string{"a", "b"}, nil},
	} {
		if err := departGrab(t, db, tc.grab, tc.ix, tc.ids...); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	if departGrab(t, db, s.NewGrab(), "ix") == nil || departGrab(t, db, s.NewGrab(), "", "z") == nil {
		t.Error("a download of nothing left")
	}

	for _, tc := range []struct {
		name    string
		id      string
		outcome GrabOutcome
		key     string
		want    error
	}{
		{"unknown", "none", GrabSaved, "k", ErrStale},
		{"first answer", first.ID, GrabSaved, "k", nil},
		{"the same again", first.ID, GrabSaved, "k", nil},
		{"another answer", first.ID, GrabRefused, "", ErrStale},
	} {
		if err := s.SettleGrab(ctx, tc.id, tc.outcome, tc.key); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("settle, %s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	if s.SettleGrab(ctx, first.ID, GrabUnclear, "") == nil {
		t.Error("settled without an outcome")
	}
	for _, id := range []string{"a", "b"} {
		if r, err := s.LookupGrab(ctx, "ix", []string{"none", id}); err != nil || r.ID != first.ID || r.Outcome != GrabSaved || r.ContentKey != "k" || r.SentAt.IsZero() || r.SettledAt.IsZero() {
			t.Errorf("receipt by %s: %+v, %v", id, r, err)
		}
	}

	// Forgetting one name forgets the download, and only that one.
	check(t, s.ForgetGrabs(ctx, "ix", []string{"a"}))
	check(t, s.ForgetGrabs(ctx, "ix", nil))
	for _, tc := range []struct {
		ix, id string
		left   bool
	}{{"ix", "a", false}, {"ix", "b", false}, {"ix", "c", true}, {"iy", "a", true}, {"iy", "b", true}} {
		if _, err := s.LookupGrab(ctx, tc.ix, []string{tc.id}); (err == nil) != tc.left || err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("%s at %s after Unblock: %v", tc.id, tc.ix, err)
		}
	}
	check(t, departGrab(t, db, s.NewGrab(), "ix", "a"))
}

// A permission is spent by its first departure, committed or not.
func TestGrabPermissionIsForOneDownload(t *testing.T) {
	s, db, _ := newTestStore(t)
	g := s.NewGrab()
	tx, err := db.BeginTx(t.Context(), nil)
	check(t, err)
	defer tx.Rollback()
	check(t, g.Depart(t.Context(), tx, "ix", []string{"a"}))
	if store.DialectOf(db) == store.Postgres { // SQLite has one writer
		if err := departGrab(t, db, g, "ix", "b"); !errors.Is(err, errGrabUsed) {
			t.Errorf("beside the first: %v", err)
		}
	}
	check(t, tx.Rollback())
	if err := departGrab(t, db, g, "ix", "b"); !errors.Is(err, errGrabUsed) {
		t.Errorf("after the first was taken back: %v", err)
	}
	check(t, departGrab(t, db, s.NewGrab(), "ix", "a", "b"))
}

// An identity may be an address with a key in it. The receipt is found and
// forgotten by it, and does not show it.
func TestGrabReceiptShowsNoIdentity(t *testing.T) {
	s, db, _ := newTestStore(t)
	const id = "https://index.invalid/get/1?apikey=secret&user=login"
	check(t, departGrab(t, db, s.NewGrab(), "ix", id, "a"))
	rows, err := db.QueryContext(t.Context(), `SELECT release_id FROM keep_grabs`)
	check(t, err)
	defer rows.Close()
	n := 0
	for ; rows.Next(); n++ {
		var stored string
		check(t, rows.Scan(&stored))
		if raw, err := hex.DecodeString(stored); err != nil || len(raw) != 32 {
			t.Errorf("stored %q", stored)
		}
	}
	check(t, rows.Err())
	if n != 2 {
		t.Errorf("%d rows", n)
	}
	if _, err := s.LookupGrab(t.Context(), "ix", []string{id}); err != nil {
		t.Error(err)
	}
	check(t, s.ForgetGrabs(t.Context(), "ix", []string{id}))
	if _, err := s.LookupGrab(t.Context(), "ix", []string{"a"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("after it was forgotten: %v", err)
	}
}

// A database of the version before gains the table.
func TestGrabUpgrade(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	for _, stmt := range []string{
		`DROP TABLE keep_grabs`,
		`DELETE FROM schema_migrations WHERE component='keep' AND version=29`,
	} {
		must(db.ExecContext(ctx, stmt))
	}
	for range 2 {
		check(t, store.Migrate(ctx, db))
	}
	check(t, departGrab(t, db, NewStore(db, nil).NewGrab(), "ix", "a"))
}
