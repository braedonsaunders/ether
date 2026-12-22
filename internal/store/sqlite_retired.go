package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// DeleteRetiredSQLiteRows empties a table that an upgrade has already
// replaced or abandoned. keys is its primary key, or nil for a rowid
// table. An index mismatch in this disposable copy must not strand the
// upgrade. Discard its ordinary indexes and, only if necessary, rebuild
// the indexes SQLite keeps for its constraints from the table's rows.
func DeleteRetiredSQLiteRows(ctx context.Context, tx *sql.Tx, table string, keys []string, limit int) (sql.Result, error) {
	if !strings.HasSuffix(table, "_retired") {
		return nil, fmt.Errorf("store: cannot retire rows from %q", table)
	}
	name := "main." + quoteIdent(table)
	key := "rowid"
	if len(keys) > 0 {
		quoted := make([]string, len(keys))
		for i, column := range keys {
			quoted[i] = quoteIdent(column)
		}
		key = strings.Join(quoted, ",")
	}
	query := `DELETE FROM ` + name + ` WHERE (` + key + `) IN (SELECT ` + key + ` FROM ` + name + ` LIMIT ?)`
	res, err := tx.ExecContext(ctx, query, limit)
	if !IsSQLiteIndexCorrupt(err) {
		if IsCorrupt(err) {
			err = fmt.Errorf("could not read retired table %q: %w", table, err)
		}
		return res, err
	}

	// SQLite aborts the failing statement. The transaction still owns the
	// migration's turn, so none of the repair or the retried DELETE can
	// commit separately from its cursor.
	indexes, repairErr := dropRetiredSQLiteIndexes(ctx, tx, table)
	if repairErr != nil {
		return nil, fmt.Errorf("could not remove indexes from retired table %q: %w", table, errors.Join(err, repairErr))
	}
	if len(indexes) > 0 {
		storeLog().Warn("store: discarding indexes from a retired table after an index mismatch",
			"table", table, "indexes", indexes, "err", err)
		res, err = tx.ExecContext(ctx, query, limit)
	}
	if IsSQLiteIndexCorrupt(err) {
		// Primary-key and UNIQUE autoindexes cannot be dropped.
		if _, repairErr = tx.ExecContext(ctx, `REINDEX `+name); repairErr != nil {
			return nil, fmt.Errorf("could not rebuild the constraint indexes of retired table %q from its rows: %w", table, errors.Join(err, repairErr))
		}
		storeLog().Warn("store: rebuilt constraint indexes of a retired table after an index mismatch", "table", table)
		res, err = tx.ExecContext(ctx, query, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("could not retire rows from %q after repairing indexes: %w", table, err)
	}
	return res, nil
}

// IsSQLiteIndexCorrupt reports SQLite's specific index mismatch error.
func IsSQLiteIndexCorrupt(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CORRUPT_INDEX
}

func dropRetiredSQLiteIndexes(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_index_list(?, 'main') WHERE origin='c' ORDER BY name`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var indexes []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		indexes = append(indexes, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, name := range indexes {
		if _, err := tx.ExecContext(ctx, `DROP INDEX main.`+quoteIdent(name)); err != nil {
			return nil, fmt.Errorf("drop index %q: %w", name, err)
		}
	}
	return indexes, nil
}
