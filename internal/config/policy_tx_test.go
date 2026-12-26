package config

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

var errBusyDatabase = errors.New("busy")

// oneWriter is a database that takes one write at a time, as SQLite does.
type oneWriter struct {
	db   *sql.DB
	slot chan struct{}
}

func newOneWriter(t *testing.T) *oneWriter {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE epoch(n INTEGER); INSERT INTO epoch VALUES(0)`); err != nil {
		t.Fatal(err)
	}
	return &oneWriter{db: db}
}

func (w *oneWriter) begin(ctx context.Context, wait time.Duration) (*sql.Tx, error) {
	if wait < time.Second && w.db.Stats().InUse > 0 {
		return nil, errBusyDatabase
	}
	return w.db.BeginTx(ctx, nil)
}

// policy publishes with w. Where refuses, a busy database refuses at once also whoever
// would wait.
func (w *oneWriter) policy(refuses bool) PolicyTx {
	return PolicyTx{Begin: func(ctx context.Context, wait time.Duration) (*sql.Tx, error) {
		if refuses {
			wait = 0
		}
		return w.begin(ctx, wait)
	}, Publish: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE epoch SET n=n+1`)
		return err
	}}
}

func (w *oneWriter) epoch(t *testing.T) (n int) {
	t.Helper()
	if err := w.db.QueryRow(`SELECT n FROM epoch`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A change of what viewers may see that the database refuses isn't saved, and
// nobody's page waits for it or is refused by it, before or after.
func TestVisibilityChangeIsSavedWithItsNoteOrNotAtAll(t *testing.T) {
	dir, w := t.TempDir(), newOneWriter(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.SetPolicyEpoch(func() error { return errors.New("published beside its transaction") })
	s.SetPolicyTx(w.policy(true))
	told := 0
	s.Subscribe(func(Config) { told++ })
	was := s.Get().Catalog.IncludeAdult
	change := func() error {
		return s.Update(func(c *Config) error { c.Catalog.IncludeAdult = !was; return nil })
	}
	stored := func() bool {
		t.Helper()
		again, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return again.Get().Catalog.IncludeAdult
	}
	lease := func() {
		t.Helper()
		release, err := s.AcquirePolicy(t.Context())
		if err != nil {
			t.Fatalf("a page is refused: %v", err)
		}
		release()
		if _, err := s.AcquirePolicySnapshot(t.Context()); err != nil {
			t.Fatalf("a page is refused: %v", err)
		}
	}
	busy, err := w.begin(t.Context(), policyWait)
	if err != nil {
		t.Fatal(err)
	}
	if err := change(); !errors.Is(err, errBusyDatabase) {
		t.Fatalf("saved beside a busy database: %v", err)
	}
	if s.Get().Catalog.IncludeAdult != was || stored() != was || told != 0 {
		t.Fatal("a refused change was saved")
	}
	lease()
	if err := busy.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := change(); err != nil {
		t.Fatal(err)
	}
	if s.Get().Catalog.IncludeAdult == was || stored() == was || told != 1 || w.epoch(t) != 1 {
		t.Fatalf("not saved with its note: told %d times, epoch %d", told, w.epoch(t))
	}
	lease()
	// Nothing about what viewers may see: the database isn't asked.
	if err := s.Update(func(c *Config) error { c.Server.Port++; return nil }); err != nil || w.epoch(t) != 1 {
		t.Fatalf("%v, epoch %d", err, w.epoch(t))
	}
}

// Whoever waits for the database to save such a change keeps no page waiting, and a
// page that holds a lease while it writes never waits for a change that waits for it.
func TestVisibilityChangeAndLeasesNeverWaitForEachOther(t *testing.T) {
	w := newOneWriter(t)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := w.policy(false)
	waits, begin := make(chan struct{}, 1), p.Begin
	p.Begin = func(ctx context.Context, wait time.Duration) (*sql.Tx, error) {
		if wait > policyLockedWait {
			select {
			case waits <- struct{}{}:
			default:
			}
		}
		return begin(ctx, wait)
	}
	s.SetPolicyTx(p)
	busy, err := w.begin(t.Context(), policyWait)
	if err != nil {
		t.Fatal(err)
	}
	// This page has its lease before the change and writes under it.
	hold, err := s.AcquirePolicy(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	saved := make(chan error, 1)
	go func() {
		saved <- s.Update(func(c *Config) error { c.Catalog.IncludeAdult = !c.Catalog.IncludeAdult; return nil })
	}()
	<-waits
	// Other pages open while the change waits for the database.
	for range 3 {
		release, err := s.AcquirePolicy(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	written := make(chan error, 1)
	go func() {
		tx, err := w.begin(t.Context(), policyWait)
		if err == nil {
			err = tx.Commit()
		}
		hold()
		written <- err
	}()
	if err := busy.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-written, <-saved); err != nil {
		t.Fatal(err)
	}
	if n := w.epoch(t); n != 1 {
		t.Fatalf("epoch %d", n)
	}
}

// A server with people always has leases out, and a busy database somebody who is
// quicker at the writer. The answer comes all the same, with nothing saved, and pages
// wait no longer for a try than policyLockedWait.
func TestVisibilityChangeEndsWhileLeasesAreOutAndTheDatabaseIsBusy(t *testing.T) {
	defer func(wait time.Duration) { policyWait = wait }(policyWait)
	policyWait = 600 * time.Millisecond
	w := newOneWriter(t)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	page := func() func() {
		release, err := s.AcquirePolicy(t.Context())
		if err != nil {
			t.Errorf("a page is refused: %v", err)
			return func() {}
		}
		return release
	}
	var waits []time.Duration
	p, was := w.policy(false), s.Get().Catalog.IncludeAdult
	p.Begin = func(ctx context.Context, wait time.Duration) (*sql.Tx, error) {
		if waits = append(waits, wait); len(waits)%2 == 0 { // under the lock
			time.Sleep(wait)
			return nil, errBusyDatabase
		}
		// The lease of a page is out when the writer is had, and ends soon after.
		time.AfterFunc(20*time.Millisecond, page())
		return w.begin(ctx, policyWait)
	}
	s.SetPolicyTx(p)
	if err := s.Update(func(c *Config) error { c.Catalog.IncludeAdult = !was; return nil }); !errors.Is(err, errBusyDatabase) {
		t.Fatalf("saved beside a busy database: %v", err)
	}
	if s.Get().Catalog.IncludeAdult != was || w.epoch(t) != 0 {
		t.Fatal("a refused change was saved")
	}
	if len(waits) < 4 || waits[0] != policyWait {
		t.Errorf("tried with %v", waits)
	}
	for i := 1; i < len(waits); i++ {
		if i%2 == 1 && waits[i] != policyLockedWait || i%2 == 0 && waits[i] >= waits[i-2] {
			t.Errorf("try %d waits %s after %v", i, waits[i], waits[:i])
		}
	}
	page()()
}

// Where a change is noted after it is saved, a refused note is tried again until it
// is taken: saving the same once more changes nothing and must not be needed.
func TestRefusedNoteIsPublishedLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		refused, bumps := 3, 0
		s.SetPolicyEpoch(func() error {
			bumps++
			if refused--; refused >= 0 {
				return errBusyDatabase
			}
			return nil
		})
		set := func() error {
			return s.Update(func(c *Config) error { c.Catalog.IncludeAdult = true; return nil })
		}
		if err := set(); !errors.Is(err, errBusyDatabase) {
			t.Fatal(err)
		}
		if err := set(); !errors.Is(err, errBusyDatabase) {
			t.Fatalf("the same once more says %v while its note is refused", err)
		}
		if _, err := s.AcquirePolicy(t.Context()); err == nil {
			t.Fatal("a lease before the note is there")
		}
		time.Sleep(3 * policyRetry)
		synctest.Wait()
		release, err := s.AcquirePolicy(t.Context())
		if err != nil {
			t.Fatalf("pages stay refused after %d tries: %v", bumps, err)
		}
		release()
		time.Sleep(time.Hour)
		if bumps != 4 {
			t.Errorf("published %d times", bumps)
		}
		s.SetPolicyEpoch(nil)
	})
}
