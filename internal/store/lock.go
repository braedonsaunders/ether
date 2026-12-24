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
// shown are other names of the work, for SessionLocked to find. They are taken
// shared in the same statement, so nobody waits for them; nobody may use them
// as key.
func SessionLock(ctx context.Context, db *sql.DB, key string, shown ...string) (unlock func(), err error) {
	for {
		unlock, acquired, err := sessionLock(ctx, db, key, false, shown...)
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
	return sessionLock(ctx, db, key, false)
}

// TrySharedSessionLock acquires a lock compatible with other shared holders.
func TrySharedSessionLock(ctx context.Context, db *sql.DB, key string) (func(), bool, error) {
	return sessionLock(ctx, db, key, true)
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
func TryWorkerSessionLock(ctx context.Context, db *sql.DB, key string, shared bool) (func(), bool, error) {
	if pools, ok := postgresWorkers.Load(db); ok {
		db = pools.(postgresWorkPools).workerLock
	}
	return sessionLock(ctx, db, key, shared)
}

func sessionLock(ctx context.Context, db *sql.DB, key string, shared bool, shown ...string) (unlock func(), acquired bool, err error) {
	if db == nil || DialectOf(db) != Postgres {
		return nil, true, nil
	}
	if pools, ok := postgresWorkers.Load(db); ok {
		db = pools.(postgresWorkPools).locks
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, false, err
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
		conn.Close()
		return nil, false, err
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
		conn.Close()
	}, true, nil
}
