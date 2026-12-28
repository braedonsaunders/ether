package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"hash/fnv"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// LockKey serialises transactions that use the same key until tx ends: a
// check-then-insert ("count a user's streams, then reserve one") done
// inside the lock is atomic across every node sharing the database. d is
// the database's dialect (DialectOf; *sql.Tx does not expose its driver).
//
// On PostgreSQL it takes pg_advisory_xact_lock on a 64-bit hash of key
// (the single-key space, which never overlaps the cluster's two-key leader
// lock); the lock is released at commit or rollback. On SQLite it is a
// no-op: Ether opens SQLite with _txlock=immediate, so every transaction
// already holds the database's write lock from BEGIN.
func LockKey(ctx context.Context, d Dialect, tx *sql.Tx, key string) error {
	if tx == nil || d != Postgres {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(CAST(? AS BIGINT))`, lockHash(key))
	return err
}

// LockHash maps key to a signed 64-bit advisory lock id.
func LockHash(key string) int64 {
	h := fnv.New64a()
	h.Write([]byte("ether:" + key))
	return int64(h.Sum64())
}

func lockHash(key string) int64 {
	return LockHash(key)
}

// SessionLock holds the lock for key across every node sharing a
// PostgreSQL database until unlock is called, for work that spans more
// than one transaction (a site login, for example). It uses the same key
// space as LockKey on a connection reserved for the lock; if releasing
// fails, that connection is discarded, which drops the lock with the
// session. Waiting honours ctx. On SQLite it returns nil, nil: there is
// one node, so callers keep their in-process lock.
//
// It has a connection for as long as it is held, one of lockPlacesAll. Work behind the
// scenes takes all but one, and the last is for what somebody waits for
// (PersonSessionLock).
func SessionLock(ctx context.Context, db *sql.DB, key string) (unlock func(), err error) {
	return waitSessionLock(ctx, db, key, lockForWork)
}

// PersonSessionLock is SessionLock for what somebody waits for, a grab before a play for
// example. However many locks work behind the scenes holds, it finds a connection.
func PersonSessionLock(ctx context.Context, db *sql.DB, key string) (unlock func(), err error) {
	return waitSessionLock(ctx, db, key, lockForPerson)
}

// HomeSessionLock saves a second server the work of building a Home that another one
// builds just now, and waits for that one. Without a free connection the Home is built
// without it, and unlock is nil.
func HomeSessionLock(ctx context.Context, db *sql.DB, key string) (unlock func(), err error) {
	return waitSessionLock(ctx, db, key, lockForHome)
}

// TryHomeSessionLock is HomeSessionLock that doesn't wait for the other server.
func TryHomeSessionLock(ctx context.Context, db *sql.DB, key string) (unlock func(), acquired bool, err error) {
	return sessionLock(ctx, db, key, false, lockForHome)
}

type lockUse int

const (
	lockForWork lockUse = iota
	lockForPerson
	lockForHome
	lockForWorker // the node's worker lease has a pool of its own
)

// Nothing asks for a second place for work while it holds one: three that did could wait
// for each other for good.
const (
	lockPlacesAll  = 4
	lockPlacesWork = lockPlacesAll - 1 // for work behind the scenes and Homes
	lockPlacesHome = 2
)

// lockPlaces shares out the connections of the pool for locks.
type lockPlaces struct{ work, home chan struct{} }

func newLockPlaces() *lockPlaces {
	return &lockPlaces{work: make(chan struct{}, lockPlacesWork), home: make(chan struct{}, lockPlacesHome)}
}

// take returns nil and no error for a Home that finds no place.
func (p *lockPlaces) take(ctx context.Context, use lockUse) (free func(), err error) {
	switch use {
	case lockForWork:
		select {
		case p.work <- struct{}{}:
			return func() { <-p.work }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case lockForHome:
		select {
		case p.home <- struct{}{}:
		default:
			return nil, nil
		}
		select {
		case p.work <- struct{}{}:
			return func() { <-p.work; <-p.home }, nil
		default:
			<-p.home
			return nil, nil
		}
	}
	return func() {}, nil
}

func waitSessionLock(ctx context.Context, db *sql.DB, key string, use lockUse) (unlock func(), err error) {
	for {
		unlock, acquired, err := sessionLock(ctx, db, key, false, use)
		if acquired || err != nil {
			return unlock, err
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// TrySessionLock acquires a session lock without waiting for its current holder.
func TrySessionLock(ctx context.Context, db *sql.DB, key string) (unlock func(), acquired bool, err error) {
	return sessionLock(ctx, db, key, false, lockForWork)
}

// TrySharedSessionLock acquires a lock compatible with other shared holders.
func TrySharedSessionLock(ctx context.Context, db *sql.DB, key string) (func(), bool, error) {
	return sessionLock(ctx, db, key, true, lockForWork)
}

// TryWorkerSessionLock reserves the node's long-lived worker lease without
// using a slot reserved for short-lived session locks. It uses the same
// PostgreSQL advisory lock namespace as the other session lock methods.
func TryWorkerSessionLock(ctx context.Context, db *sql.DB, key string, shared bool) (func(), bool, error) {
	if pools, ok := postgresWorkers.Load(db); ok {
		db = pools.(postgresWorkPools).workerLock
	}
	return sessionLock(ctx, db, key, shared, lockForWorker)
}

// LockConn is a connection to hold a lock on that work behind the scenes takes by itself,
// while the work runs on others. done gives it back. PostgreSQL doesn't let go of it by
// itself when it hears nothing (identify).
func LockConn(ctx context.Context, db *sql.DB) (conn *sql.Conn, done func(), err error) {
	return lockConn(ctx, db, lockForWork)
}

// lockConn returns no connection and no error for a Home that finds no place.
func lockConn(ctx context.Context, db *sql.DB, use lockUse) (conn *sql.Conn, done func(), err error) {
	free := func() {}
	if pools, ok := postgresWorkers.Load(db); ok {
		p := pools.(postgresWorkPools)
		db = p.locks
		if free, err = p.places.take(ctx, use); err != nil || free == nil {
			return nil, nil, err
		}
	}
	if conn, err = db.Conn(ctx); err != nil {
		free()
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close(); free() }, nil
}

func sessionLock(ctx context.Context, db *sql.DB, key string, shared bool, use lockUse) (unlock func(), acquired bool, err error) {
	if db == nil || DialectOf(db) != Postgres {
		return nil, true, nil
	}
	conn, done, err := lockConn(ctx, db, use)
	if err != nil {
		return nil, false, err
	}
	if conn == nil {
		return nil, true, nil
	}
	id := lockHash(key)
	acquired = true
	if shared {
		err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock_shared(CAST(? AS BIGINT))`, id).Scan(&acquired)
	} else {
		err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(CAST(? AS BIGINT))`, id).Scan(&acquired)
	}
	if err != nil || !acquired {
		if err != nil {
			// A canceled acquire may have reached the server.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		done()
		return nil, false, err
	}
	// A lock can outlive the acquisition deadline. Retain its accounting
	// without keeping the caller's request or transaction alive.
	releaseCtx := CarryQueryStats(perftrace.WithOrigin(context.Background(), perftrace.Origin(ctx)), ctx)
	return func() {
		uctx, cancel := context.WithTimeout(releaseCtx, 5*time.Second)
		defer cancel()
		query := `SELECT pg_advisory_unlock(CAST(? AS BIGINT))`
		if shared {
			query = `SELECT pg_advisory_unlock_shared(CAST(? AS BIGINT))`
		}
		if _, err := conn.ExecContext(uctx, query, id); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		done()
	}, true, nil
}
