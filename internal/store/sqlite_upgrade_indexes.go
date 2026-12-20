package store

import (
	"context"
	"database/sql"
	"fmt"
)

// SQLiteIndex is one independently buildable index in an online upgrade.
// Its name must differ from the original migration's name so an older binary
// can still apply its original DDL after a partial or complete online build.
type SQLiteIndex struct {
	Name string
	DDL  string
}

// RegisterSQLiteDeferredIndexes adds an online alternative to a version 1
// index-only migration. Only the original DDL may record the legacy version.
func RegisterSQLiteDeferredIndexes(component string, indexes []SQLiteIndex) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component == component && m.version == 1 && len(m.sqliteIndexes) == 0 && len(indexes) != 0 {
			m.sqliteIndexes = append([]SQLiteIndex(nil), indexes...)
			return
		}
	}
	panic("store: invalid deferred SQLite index registration for " + component)
}

func sqliteIndexesReady(ctx context.Context, db *sql.DB, indexes []SQLiteIndex) (bool, error) {
	names := make([]any, 0, len(indexes))
	for _, index := range indexes {
		names = append(names, index.Name)
	}
	var count int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.sqlite_schema WHERE type='index' AND name IN (`+Placeholders(len(names))+`)`, names...).Scan(&count)
	return count == len(names), err
}

// DeferredSQLiteIndexesReady reports whether the complete online set is
// present. An index is only published together with its statistics.
func DeferredSQLiteIndexesReady(ctx context.Context, db *sql.DB, component string) (bool, error) {
	for _, m := range registered() {
		if m.component == component && m.version == 1 && len(m.sqliteIndexes) != 0 {
			return sqliteIndexesReady(ctx, db, m.sqliteIndexes)
		}
	}
	return false, fmt.Errorf("unknown deferred index component %q", component)
}

// ApplyDeferredIndex takes a new background writer turn for each missing
// index. A foreground writer can interrupt the current index without
// discarding earlier commits.
func ApplyDeferredIndex(ctx context.Context, db *sql.DB, component string) error {
	for _, m := range registered() {
		if m.component != component || m.version != 1 {
			continue
		}
		if len(m.sqliteIndexes) == 0 {
			return migrateSQLiteSteps(ctx, db, nil, nil, []migration{m})
		}
		var legacy bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=1)`, component).Scan(&legacy); err != nil || legacy {
			return err
		}
		for _, index := range m.sqliteIndexes {
			exists, err := sqliteIndexesReady(ctx, db, []SQLiteIndex{index})
			if err != nil {
				return err
			}
			if !exists {
				if err := buildDeferredSQLiteIndex(ctx, db, index); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return fmt.Errorf("unknown deferred index component %q", component)
}

func buildDeferredSQLiteIndex(ctx context.Context, db *sql.DB, index SQLiteIndex) error {
	return yieldingWrite(ctx, db, func(build context.Context) error {
		return CreateIndexAnalyzed(build, db, index.Name, index.DDL)
	})
}
