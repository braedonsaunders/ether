package store

import (
	"context"
	"database/sql"
	"fmt"
)

// RetireSQLiteTable takes a table out of use in tx, which must have dropped the triggers
// and views that name it, and reports whether there was one. It only gives the table
// another name, whatever its size: online work drops every table of such a name, one
// index per turn and then the table, and reads each before it takes the turn
// (resumeSwaps).
func RetireSQLiteTable(ctx context.Context, tx *sql.Tx, table string) (retired bool, err error) {
	if retired, err = sqliteTableExists(ctx, tx, table); err != nil || !retired {
		return false, err
	}
	// The usual way to rename reads every trigger there is, also those that call the
	// functions of other packages.
	var legacy int
	if err := tx.QueryRowContext(ctx, `PRAGMA legacy_alter_table`).Scan(&legacy); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA legacy_alter_table=ON`); err != nil {
		return false, err
	}
	defer func() {
		if _, restored := tx.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA legacy_alter_table=%d`, legacy)); err == nil {
			err = restored
		}
	}()
	_, err = tx.ExecContext(ctx, `ALTER TABLE `+quoteIdent(table)+` RENAME TO `+quoteIdent(newTableSwap(table).retired))
	return err == nil, err
}

// ForgetMigration removes the record of a migration that no longer exists, so that an
// older version that still has it takes it for not applied.
func ForgetMigration(ctx context.Context, tx *sql.Tx, component string, version int) error {
	if _, err := tx.ExecContext(ctx, createMigrationProgress); err != nil {
		return err
	}
	for _, table := range []string{"schema_migrations", "schema_migration_progress"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE component=? AND version=?`, component, version); err != nil {
			return err
		}
	}
	return nil
}
