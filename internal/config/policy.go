package config

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"time"
)

// SetPolicyEpoch binds durable invalidation after a visibility configuration
// transition. The lease excludes local publication through receipt commit.
func (s *Store) SetPolicyEpoch(bump func() error) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.policyBump = bump
}

func velaLivePreview(c Config) string {
	if mode, ok := c.Frontends["vela"].Settings["livePreview"].(string); ok {
		switch mode {
		case "on-click", "off":
			return mode
		}
	}
	return "auto"
}

func samePolicy(a, b Config) bool {
	return a.Spike.Enabled == b.Spike.Enabled && velaLivePreview(a) == velaLivePreview(b) && reflect.DeepEqual(a.Catalog, b.Catalog) && reflect.DeepEqual(a.Personalize, b.Personalize) && reflect.DeepEqual(a.Availability, b.Availability) && reflect.DeepEqual(a.Quality, b.Quality) && reflect.DeepEqual(a.Resolver, b.Resolver) && reflect.DeepEqual(a.Usenet.WithoutStreamParallelism(), b.Usenet.WithoutStreamParallelism()) && reflect.DeepEqual(a.Debrid, b.Debrid) && reflect.DeepEqual(a.Indexers, b.Indexers)
}

func (s *Store) policyUpdate(update func() error) error {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	before := s.Read()
	err := update()
	if s.policyBump != nil && (s.policyErr != nil || !samePolicy(before, s.Read())) {
		s.policyErr = s.policyBump()
		if s.policyErr != nil {
			s.publishPolicyLater()
			return s.policyErr
		}
	}
	return err
}

// policyRetry is how long after a refused publication the next is tried.
const policyRetry = 5 * time.Second

// publishPolicyLater publishes a saved change that the database has refused, until
// it takes it: no lease is given out before. Called with policyMu held.
func (s *Store) publishPolicyLater() {
	if s.policyLater {
		return
	}
	s.policyLater = true
	time.AfterFunc(policyRetry, func() {
		s.policyMu.Lock()
		defer s.policyMu.Unlock()
		s.policyLater = false
		if s.policyErr == nil || s.policyBump == nil {
			return
		}
		if s.policyErr = s.policyBump(); s.policyErr != nil {
			s.publishPolicyLater()
		}
	})
}

// PolicyTx publishes a visibility change in the transaction that saves it.
type PolicyTx struct {
	// Begin begins a write, or fails when the database is busy for longer than wait.
	Begin   func(ctx context.Context, wait time.Duration) (*sql.Tx, error)
	Publish func(ctx context.Context, tx *sql.Tx) error
}

// SetPolicyTx has a standalone server save a visibility change only once the
// database takes it. SetPolicyEpoch is what remains for a cluster.
func (s *Store) SetPolicyTx(tx PolicyTx) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.policyTx = tx
}

// policySaver returns how to save a change with the database, if there is one and
// edit changes what viewers may see.
func (s *Store) policySaver(edit func(*Config) error) (PolicyTx, bool, error) {
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	if s.policyTx.Begin == nil || s.Clustered() {
		return PolicyTx{}, false, nil
	}
	s.mu.RLock()
	raw := s.storedConfig()
	s.mu.RUnlock()
	next, err := s.prepareUpdate(raw, edit)
	if err != nil {
		return PolicyTx{}, false, err
	}
	return s.policyTx, s.policyErr != nil || !samePolicy(s.effectiveConfig(raw), s.effectiveConfig(next)), nil
}

// policyWait is how long whoever saves such a change waits, all tries together.
var policyWait = 30 * time.Second

// policyLockedWait is how much of it pages may wait, too.
const policyLockedWait = 250 * time.Millisecond

// beginPolicyWrite begins a write and takes policyMu. Neither waits for the other for
// long: a lease is held while its receipts are written, so whoever holds the writer
// and waits for the lock waits for somebody who waits for the writer; and whoever
// holds the lock and waits for the writer keeps every page waiting that needs a lease.
func (s *Store) beginPolicyWrite(ctx context.Context, p PolicyTx) (*sql.Tx, error) {
	began := time.Now()
	for left := policyWait; ; {
		tx, err := p.Begin(ctx, left)
		if err != nil {
			return nil, err
		}
		if s.policyMu.TryLock() {
			return tx, nil
		}
		// Leases are out. Their writes end soon, now that the writer is free.
		if err := tx.Rollback(); err != nil {
			return nil, err
		}
		s.policyMu.Lock()
		if tx, err = p.Begin(ctx, policyLockedWait); err == nil {
			return tx, nil
		}
		s.policyMu.Unlock()
		if left = policyWait - time.Since(began); left <= 0 {
			return nil, err
		}
	}
}

// AcquirePolicy keeps local policy stable and refuses a cluster cache whose
// shared document has not caught up with the authoritative database version.
func (s *Store) AcquirePolicy(ctx context.Context) (func(), error) {
	for attempt := 0; ; attempt++ {
		release, err := s.acquirePolicy(ctx)
		if !errors.Is(err, errPolicyLag) || attempt == 1 {
			return release, err
		}
		if err := s.RefreshShared(ctx); err != nil {
			return nil, err
		}
	}
}

var errPolicyLag = errors.New("config: policy cache is behind shared settings")

func (s *Store) acquirePolicy(ctx context.Context) (func(), error) {
	s.policyMu.RLock()
	fail := func(err error) (func(), error) { s.policyMu.RUnlock(); return nil, err }
	if s.policyErr != nil {
		return fail(s.policyErr)
	}
	s.mu.RLock()
	b, version := s.shared, s.sharedVer
	s.mu.RUnlock()
	if b != nil {
		current, err := b.SharedVersion(ctx)
		if err != nil {
			return fail(err)
		}
		if current != version {
			return fail(errPolicyLag)
		}
	}
	return s.policyMu.RUnlock, nil
}
