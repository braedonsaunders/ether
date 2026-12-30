package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"hash/fnv"
	"strings"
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
//
// shown are other names of the work, for SessionLocked to find. They are taken
// shared in the same statement, so nobody waits for them; nobody may use them
// as key.
func SessionLock(ctx context.Context, db *sql.DB, key string, shown ...string) (unlock func(), err error) {
	return waitSessionLock(ctx, db, key, lockForWork, shown...)
}

// PersonSessionLock is SessionLock for what somebody waits for, a grab before a play for
// example. However many locks work behind the scenes holds, it finds a connection.
func PersonSessionLock(ctx context.Context, db *sql.DB, key string, shown ...string) (unlock func(), err error) {
	return waitSessionLock(ctx, db, key, lockForPerson, shown...)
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

func waitSessionLock(ctx context.Context, db *sql.DB, key string, use lockUse, shown ...string) (unlock func(), err error) {
	for {
		unlock, acquired, err := sessionLock(ctx, db, key, false, use, shown...)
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

// TrySessionLockWithCheck also returns a check on the reserved
// connection. Work that outlives a query can verify the session before
// starting another mutation.
func TrySessionLockWithCheck(ctx context.Context, db *sql.DB, key string) (unlock func(), check func(context.Context) error, acquired bool, err error) {
	var conn *sql.Conn
	unlock, acquired, err = sessionLockOn(ctx, db, key, false, lockForWork, &conn)
	if conn != nil {
		check = conn.PingContext
	}
	return
}

// TrySharedSessionLock acquires a lock compatible with other shared holders.
func TrySharedSessionLock(ctx context.Context, db *sql.DB, key string) (func(), bool, error) {
	return sessionLock(ctx, db, key, true, lockForWork)
}

// SessionLocked reports whether anybody holds the lock for one of keys. It
// takes none, not even for a moment, so no holder-to-be finds it taken. On
// SQLite it is false: callers look at their in-process lock.
func SessionLocked(ctx context.Context, db *sql.DB, keys []string) (held bool, err error) {
	if len(keys) == 0 || DialectOf(db) != Postgres {
		return false, nil
	}
	ids := make([]any, len(keys))
	for i, key := range keys {
		ids[i] = lockHash(key)
	}
	// A 64-bit key is shown in two halves, with objsubid 1.
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks
		WHERE locktype='advisory' AND granted AND objsubid=1
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
			AND ((CAST(classid AS BIGINT) << 32) | CAST(objid AS BIGINT)) IN (CAST(? AS BIGINT)`+strings.Repeat(",CAST(? AS BIGINT)", len(ids)-1)+`))`, ids...).Scan(&held)
	return held, err
}

// TryWorkerSessionLock reserves the node's long-lived worker lease without
// using a slot reserved for short-lived session locks. It uses the same
// PostgreSQL advisory lock namespace as the other session lock methods.
func TryWorkerSessionLock(ctx context.Context, db *sql.DB, key string, shared bool) (*WorkerLock, bool, error) {
	if db == nil || DialectOf(db) != Postgres {
		return &WorkerLock{}, true, nil
	}
	if pools, ok := postgresWorkers.Load(db); ok {
		db = pools.(postgresWorkPools).workerLock
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, false, err
	}
	take, release := `SELECT pg_try_advisory_lock(CAST(? AS BIGINT))`, `SELECT pg_advisory_unlock(CAST(? AS BIGINT))`
	if shared {
		take, release = `SELECT pg_try_advisory_lock_shared(CAST(? AS BIGINT))`, `SELECT pg_advisory_unlock_shared(CAST(? AS BIGINT))`
	}
	l := &WorkerLock{conn: conn, release: release, id: lockHash(key), ctx: context.WithoutCancel(ctx)}
	var acquired bool
	if err := conn.QueryRowContext(ctx, take, l.id).Scan(&acquired); err != nil {
		l.drop() // the server may have taken it all the same
		return nil, false, err
	}
	if !acquired {
		_ = conn.Close()
		return nil, false, nil
	}
	return l, true, nil
}

// WorkerLock is a worker lease that is held. PostgreSQL ends it together with
// the session it was taken in, and doesn't tell: a holder asks with Held.
type WorkerLock struct {
	conn    *sql.Conn // nil on SQLite, where there is one node
	release string
	id      int64
	ctx     context.Context // for the accounting of the release
}

// Held reports whether PostgreSQL still has the session of the lock.
func (l *WorkerLock) Held(ctx context.Context) bool {
	if l.conn == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return l.conn.PingContext(ctx) == nil
}

func (l *WorkerLock) Release() {
	if l.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
	defer cancel()
	if _, err := l.conn.ExecContext(ctx, l.release, l.id); err != nil {
		l.drop()
		return
	}
	_ = l.conn.Close()
}

// drop ends the session, and with it the lock.
func (l *WorkerLock) drop() {
	_ = l.conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = l.conn.Close()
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

func sessionLock(ctx context.Context, db *sql.DB, key string, shared bool, use lockUse, shown ...string) (unlock func(), acquired bool, err error) {
	return sessionLockOn(ctx, db, key, shared, use, nil, shown...)
}

func sessionLockOn(ctx context.Context, db *sql.DB, key string, shared bool, use lockUse, locked **sql.Conn, shown ...string) (unlock func(), acquired bool, err error) {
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
	ids := []any{lockHash(key)}
	try, release := `pg_try_advisory_lock(CAST(? AS BIGINT))`, `pg_advisory_unlock(CAST(? AS BIGINT))`
	if shared {
		try, release = `pg_try_advisory_lock_shared(CAST(? AS BIGINT))`, `pg_advisory_unlock_shared(CAST(? AS BIGINT))`
	}
	if len(shown) > 0 {
		for _, name := range shown {
			ids = append(ids, lockHash(name))
		}
		// CASE takes the names only once the key is held.
		try = `CASE WHEN ` + try + ` THEN pg_try_advisory_lock_shared(CAST(? AS BIGINT)) IS NOT NULL` +
			strings.Repeat(` AND pg_try_advisory_lock_shared(CAST(? AS BIGINT)) IS NOT NULL`, len(shown)-1) + ` ELSE false END`
		release += strings.Repeat(`, pg_advisory_unlock_shared(CAST(? AS BIGINT))`, len(shown))
	}
	err = conn.QueryRowContext(ctx, `SELECT `+try, ids...).Scan(&acquired)
	if err != nil || !acquired {
		if err != nil {
			// A canceled acquire may have reached the server.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		done()
		return nil, false, err
	}
	if locked != nil {
		*locked = conn
	}
	// A lock can outlive the acquisition deadline. Retain its accounting
	// without keeping the caller's request or transaction alive.
	releaseCtx := CarryQueryStats(perftrace.WithOrigin(context.Background(), perftrace.Origin(ctx)), ctx)
	return func() {
		uctx, cancel := context.WithTimeout(releaseCtx, 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(uctx, `SELECT `+release, ids...); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		done()
	}, true, nil
}
