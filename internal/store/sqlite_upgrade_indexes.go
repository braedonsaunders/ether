package store

import (
	"context"
	"database/sql"
	"fmt"
)

// SQLiteIndex is one independently buildable index in an online upgrade.
// Its name must differ from the original migration's name: an older binary
// must still be able to apply its original DDL after a partial online build.
type SQLiteIndex struct {
	Name string
	DDL  string
}

// RegisterSQLiteDeferredIndexes binds the online alternative to an existing
// index-only migration. A complete set satisfies the migration on this
// binary. The original ledger entry remains reserved for the original DDL.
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

type preemptibleSQLiteIndexKey struct{}

func DeferredSQLiteIndexesReady(ctx context.Context, db *sql.DB, component string) (bool, error) {
	for _, m := range registered() {
		if m.component == component && m.version == 1 && len(m.sqliteIndexes) != 0 {
			return sqliteIndexesReady(ctx, db, m.sqliteIndexes)
		}
	}
	return false, fmt.Errorf("unknown deferred index component %q", component)
}

// ApplyDeferredIndex builds and analyses one index per transaction. An
// interrupt rolls back only the current index; already analysed indexes
// survive restart and are skipped on the next pass.
func ApplyDeferredIndex(ctx context.Context, db *sql.DB, component string) error {
	for _, m := range registered() {
		if m.component != component || m.version != 1 || len(m.sqliteIndexes) == 0 {
			continue
		}
		for _, index := range m.sqliteIndexes {
			exists, err := sqliteIndexesReady(ctx, db, []SQLiteIndex{index})
			if err != nil {
				return err
			}
			if exists {
				continue
			}
			build, cancel := context.WithCancel(ctx)
			build = context.WithValue(WithoutSQLiteWriterWait(build), preemptibleSQLiteIndexKey{}, cancel)
			err = CreateIndexAnalyzed(build, db, index.Name, index.DDL)
			interrupted := build.Err()
			cancel()
			if interrupted != nil {
				return interrupted
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("unknown deferred index component %q", component)
}
