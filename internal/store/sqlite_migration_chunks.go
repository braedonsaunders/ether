package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func migrateSQLiteChunks(ctx context.Context, db *sql.DB, m migration) error {
	if _, err := db.ExecContext(ctx, createMigrationProgress); err != nil {
		return err
	}
	gate := gateOfDB(ctx, db)
	for {
		gate.extendMaintenance(time.Now().Add(maintenanceHold))
		done, err := migrateSQLiteChunk(ctx, db, m)
		if err != nil {
			return err
		}
		// wal_autocheckpoint is off and the maintenance hold keeps the
		// background checkpoint out, so an uncheckpointed backfill's WAL
		// would grow by every chunk it writes; later chunks then read
		// through ever-longer WAL frame chains and the whole migration
		// turns quadratic. TruncateWAL self-gates on journalSizeLimit,
		// runs after the chunk transaction has committed, and gives up
		// at once (wait 0) if a reader still holds an older snapshot,
		// so it can neither lose committed work nor starve readers;
		// the next chunk retries it.
		if _, err := TruncateWAL(ctx, db, 0); err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func migrateSQLiteChunk(ctx context.Context, db *sql.DB, m migration) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var applied bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
		m.component, m.version).Scan(&applied); err != nil || applied {
		return applied, err
	}
	var cursor string
	if err := tx.QueryRowContext(ctx, `SELECT cursor FROM schema_migration_progress WHERE component=? AND version=?`,
		m.component, m.version).Scan(&cursor); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	next, done, err := m.sqliteChunk(ctx, tx, cursor)
	if err != nil {
		return false, err
	}
	switch {
	case done:
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES(?,?)`, m.component, m.version); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`, m.component, m.version); err != nil {
			return false, err
		}
		if err := analyseNewIndexes(ctx, tx); err != nil {
			return false, err
		}
		if err := reloadSQLiteChunkStatistics(ctx, tx); err != nil {
			return false, err
		}
	case next == cursor:
		return false, fmt.Errorf("chunk did not advance its cursor")
	default:
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,?,?)
			ON CONFLICT(component,version) DO UPDATE SET cursor=excluded.cursor`, m.component, m.version, next); err != nil {
			return false, err
		}
	}
	return done, tx.Commit()
}

// reloadSQLiteChunkStatistics ensures every pooled SQLite connection —
// including the connection committing this final chunk — reloads sqlite_stat1
// rows written by earlier chunks in a chunked migration.
func reloadSQLiteChunkStatistics(ctx context.Context, tx *sql.Tx) error {
	var stats int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat1'`).Scan(&stats); err != nil || stats == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS store_statistics_reload`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE VIEW store_statistics_reload AS SELECT 1`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW store_statistics_reload`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `ANALYZE sqlite_schema`)
	return err
}
