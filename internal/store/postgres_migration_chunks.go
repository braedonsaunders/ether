package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const createMigrationProgress = `CREATE TABLE IF NOT EXISTS schema_migration_progress (
	component TEXT NOT NULL, version BIGINT NOT NULL, cursor TEXT NOT NULL,
	PRIMARY KEY(component,version)
)`

func init() {
	RegisterLocalTable("schema_migration_progress")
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
				return finishDeferredPostgresIndexes(ctx, conn, gate, m, deferredPostgresIndexes(m))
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
	for {
		done, err := runPostgresMigrationChunk(ctx, conn, m)
		if err != nil || done {
			return err
		}
	}
}

func runPostgresMigrationChunk(ctx context.Context, conn *sql.Conn, m migration) (bool, error) {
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
	next, done, err := m.pgChunk(ctx, tx, cursor)
	if err != nil {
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
	return done, tx.Commit()
}
