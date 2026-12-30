package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	sqlite3 "modernc.org/sqlite/lib"
)

// RetryPostgresDeadlock reruns a whole transaction once when PostgreSQL
// confirms it aborted with SQLSTATE 40P01. Each attempt must start its own
// transaction and finish it before returning. Keep post-commit work outside.
func RetryPostgresDeadlock(ctx context.Context, apply func(context.Context) error) error {
	err := apply(ctx)
	if ctx.Err() != nil || !postgresDeadlock(err) {
		return err
	}
	return apply(ctx)
}

// longerWrite is the time for the next attempt at a write that ran out of its time. One
// write is some six questions, so a database that takes a quarter of a second for each
// never finished one within a second, and each attempt that is given up costs PostgreSQL's
// connection. Opening another takes longer than the write. The attempts at one line of the
// audit log so held the places that running plays ask on, as long as the database was slow.
func longerWrite(timeout time.Duration) time.Duration {
	return max(timeout, min(2*timeout, 4*time.Second))
}

// RetryWrite runs an idempotent background write until it succeeds, the
// database rejects it, or its owner ends the drain. Each attempt has its own
// deadline so an unavailable writer does not hold a connection indefinitely.
func RetryWrite(ctx context.Context, timeout time.Duration, apply func(context.Context) error) error {
	delay := 100 * time.Millisecond
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, timeout)
		err := apply(attempt)
		timedOut := errors.Is(attempt.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil || !IsRetryableWrite(err) && !(timedOut && errors.Is(err, sql.ErrTxDone)) {
			return err
		}
		if timedOut && pgconn.Timeout(err) {
			// On SQLite a longer attempt would keep everybody else's writes waiting.
			timeout = longerWrite(timeout)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		delay = min(2*delay, 500*time.Millisecond)
	}
	return ctx.Err()
}

func IsRetryableWrite(err error) bool {
	if IsWriteContention(err) || IsUnavailable(err) {
		return true
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code() & 0xff
		return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		switch pgErr.SQLState() {
		case "40001", "40P01", "55P03":
			return true
		}
	}
	return false
}
