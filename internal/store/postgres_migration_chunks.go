package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const createMigrationProgress = `CREATE TABLE IF NOT EXISTS schema_migration_progress (
	component TEXT NOT NULL, version BIGINT NOT NULL, cursor TEXT NOT NULL,
	PRIMARY KEY(component,version)
)`

func init() {
	RegisterLocalTable("schema_migration_progress")
	RegisterLocalTable(freshInstallMarker)
}

// Call with the migration lock held. Check the schema where CREATE would
// put the table, since one later in search_path may belong to another install.
func ensurePostgresMigrationProgress(ctx context.Context, tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.schema_migration_progress') IS NOT NULL`).Scan(&exists); err != nil || exists {
		return err
	}
	_, err := tx.ExecContext(ctx, createMigrationProgress)
	return err
}

// Chunked migrations and their dependents must run after the schema
// transaction commits. The input is already in dependency order.
func splitPostgresChunkMigrations(all []migration) (schema, chunked []migration) {
	regMu.Lock()
	defer regMu.Unlock()
	afterCommit := make(map[string]bool)
	for _, m := range all {
		if m.pgChunk != nil || m.pgTrigram != nil {
			afterCommit[m.component] = true
		}
		for dependency := range dependencies[m.component] {
			if afterCommit[dependency] {
				afterCommit[m.component] = true
			}
		}
	}
	for _, m := range all {
		if afterCommit[m.component] {
			chunked = append(chunked, m)
		} else {
			schema = append(schema, m)
		}
	}
	return schema, chunked
}

// Fresh and offline migrations finish their backfills before returning.
// Online upgrades use the background runner and the same chunk callback.
func finishPostgresChunkMigrations(ctx context.Context, db *sql.DB, gate MigrationGate, steps []migration) error {
	for _, m := range steps {
		for {
			finished, err := TryPostgresIndexBuild(ctx, db, func(conn *sql.Conn) error {
				return finishDeferredPostgresIndexes(ctx, conn, gate, m, deferredPostgresIndexes(m), false, nil, nil)
			})
			if err != nil {
				return fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
			}
			if finished {
				break
			}
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

func runPostgresMigrationChunks(ctx context.Context, conn *sql.Conn, m migration) error {
	yields := 0
	for {
		done, err := runPostgresMigrationChunk(ctx, conn, m, yields < postgresChunkStatementYields)
		if err != nil && postgresChunkYielded(ctx, err) {
			// The chunk gave way to a client write (postgresChunkLimits):
			// nothing it wrote stays, and the same range is tried again
			// shortly, smaller.
			yields++
			if census := runningCensus(); census != nil {
				census.countBackfill(fmt.Sprintf("%s/%d", m.component, m.version), CensusBackfill{ChunkYields: 1})
			}
			wait := min(time.Duration(yields)*postgresChunkLockWait, time.Second)
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		if err != nil || done {
			return err
		}
		yields = 0
	}
}

// Online chunks give way to client writes.
//
// A chunk of an online backfill holds rows (a range of its source, the
// totals it replaces) while clients write, and a client transaction that
// already holds one row the chunk needs may go on to wait for one the chunk
// holds. PostgreSQL breaks such a cycle by failing one side, and it may pick
// the client. An online chunk therefore never waits long: it waits at most
// postgresChunkLockWait for any lock (lock_timeout) and runs no statement
// longer than the server's deadlock_timeout less twice that, so in a cycle
// it gives up before the client's deadlock check runs (after
// postgresChunkStatementYields in a row, only the lock wait is bounded). A chunk that gives
// up (lock_timeout, a statement timeout, a deadlock or a serialization
// failure it was chosen for) rolls back, is not a failure, and is tried
// again; the pace takes it as a long chunk, so the next one is smaller.

// postgresChunkStatementYields is how many times in a row a chunk gives way
// before its statements run unlimited (lock_timeout still holds): a chunk
// whose rows the pace cannot shrink (it asks ChunkRows for no limit) must
// still finish on a slow disk.
const postgresChunkStatementYields = 8

// postgresChunkLockWait is the longest an online chunk waits for a lock.
const postgresChunkLockWait = 100 * time.Millisecond

type onlineChunksKey struct{}

// withOnlineChunks marks ctx as running chunks while clients write.
func withOnlineChunks(ctx context.Context) context.Context {
	return context.WithValue(ctx, onlineChunksKey{}, true)
}

func onlineChunks(ctx context.Context) bool {
	online, _ := ctx.Value(onlineChunksKey{}).(bool)
	return online
}

// postgresChunkLimits bounds tx, an online chunk, by lock_timeout and
// statement_timeout as described above.
func postgresChunkLimits(ctx context.Context, tx *sql.Tx, timed bool) error {
	var deadlockMS int64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(EXTRACT(EPOCH FROM CAST(current_setting('deadlock_timeout') AS interval))*1000 AS BIGINT)`).Scan(&deadlockMS); err != nil {
		return err
	}
	lock := min(postgresChunkLockWait.Milliseconds(), max(deadlockMS/4, 1))
	statement := max(deadlockMS-2*lock, lock)
	if !timed {
		statement = 0 // no limit
	}
	_, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout',?,true), set_config('statement_timeout',?,true)`,
		fmt.Sprintf("%dms", lock), fmt.Sprintf("%dms", statement))
	return err
}

// postgresChunkYielded reports whether an online chunk failed by giving way
// to a client write rather than by an error of its own.
func postgresChunkYielded(ctx context.Context, err error) bool {
	if !onlineChunks(ctx) || ctx.Err() != nil {
		return false
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case "55P03", "57014", "40P01", "40001":
		return true
	}
	return false
}

func runPostgresMigrationChunk(ctx context.Context, conn *sql.Conn, m migration, timed bool) (bool, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var cursor string
	err = tx.QueryRowContext(ctx, "SELECT cursor FROM schema_migration_progress WHERE component=? AND version=?", m.component, m.version).Scan(&cursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	pace := postgresChunkPace(m)
	if onlineChunks(ctx) {
		if err := postgresChunkLimits(ctx, tx, timed); err != nil {
			return false, err
		}
	}
	started := time.Now()
	next, done, err := m.pgChunk(withChunkPace(ctx, pace), tx, cursor)
	if err != nil {
		if postgresChunkYielded(ctx, err) {
			pace.observe(max(time.Since(started), 2*chunkTarget))
		}
		return false, err
	}
	if !done {
		if next == cursor {
			return false, fmt.Errorf("migration %s/%d did not advance its cursor", m.component, m.version)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,?,?)
			ON CONFLICT(component,version) DO UPDATE SET cursor=excluded.cursor`, m.component, m.version, next); err != nil {
			return false, err
		}
	}
	err = tx.Commit()
	pace.observe(time.Since(started))
	return done, err
}

// postgresChunkPaces paces each PostgreSQL backfill for as long as the
// process runs (ChunkRows).
var postgresChunkPaces sync.Map // migrationVersion -> *chunkPace

func postgresChunkPace(m migration) *chunkPace {
	pace, _ := postgresChunkPaces.LoadOrStore(migrationVersion{m.component, m.version}, &chunkPace{})
	return pace.(*chunkPace)
}
