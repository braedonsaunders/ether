package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

func migrateSQLiteChunks(ctx context.Context, db *sql.DB, m migration) error {
	if _, err := db.ExecContext(ctx, createMigrationProgress); err != nil {
		return err
	}
	for {
		done, err := migrateSQLiteChunk(ctx, db, m)
		if err != nil || done {
			return err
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
