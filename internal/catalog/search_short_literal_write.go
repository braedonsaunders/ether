package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const shortLiteralBatch = 256

type shortLiteralIndex struct {
	kind                     int
	source, id, fields       string
	pending, pendingKey, fts string
}

var shortLiteralTitle = shortLiteralIndex{
	kind: 0, source: "catalog_titles", id: "key", fields: "title,original_title",
	pending: "catalog_title_short_pending", pendingKey: "id", fts: "catalog_title_short_fts",
}

var shortLiteralAlt = shortLiteralIndex{
	kind: 1, source: "catalog_alt_titles", id: "rowid", fields: "title",
	pending: "catalog_alt_short_pending", pendingKey: "key", fts: "catalog_alt_short_fts",
}

func (index shortLiteralIndex) pendingSelect() string {
	return "SELECT p.id," + index.fields + " FROM " + index.pending +
		" p LEFT JOIN " + index.source + " t ON t." + index.id + "=p.id"
}

// indexKeys drains only the pending rows for the titles this transaction
// wrote. The trigger and the replacement FTS entry commit together.
func (index shortLiteralIndex) indexKeys(ctx context.Context, tx *sql.Tx, keys ...any) error {
	if len(keys) == 0 {
		return nil
	}
	_, _, err := index.writeRows(ctx, tx, index.pendingSelect()+
		" WHERE p."+index.pendingKey+" IN ("+placeholders(len(keys))+")", keys...)
	return err
}

// writeRows also consumes tombstones (a missing source row). The source
// trigger has already removed their FTS entries. Read and write under the
// same SQLite transaction so a concurrent raw write cannot lose invalidation.
func (index shortLiteralIndex) writeRows(ctx context.Context, tx *sql.Tx, query string, args ...any) (int, int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var ids, values []any
	var lastID int64
	columns := 2
	if index.kind == shortLiteralTitle.kind {
		columns = 3
	}
	for rows.Next() {
		var title, original sql.NullString
		dest := []any{&lastID, &title}
		if columns == 3 {
			dest = append(dest, &original)
		}
		if err := rows.Scan(dest...); err != nil {
			return 0, 0, err
		}
		ids = append(ids, lastID)
		if title.Valid {
			values = append(values, lastID, literalSearchKey(title.String))
			if columns == 3 {
				values = append(values, literalSearchKey(original.String))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, 0, err
	}
	for start := 0; start < len(values); start += shortLiteralBatch * columns {
		part := values[start:min(start+shortLiteralBatch*columns, len(values))]
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO "+index.fts+
			"(rowid,"+index.fields+") VALUES "+valueRows(len(part)/columns, columns), part...); err != nil {
			return 0, 0, err
		}
	}
	for start := 0; start < len(ids); start += shortLiteralBatch {
		part := ids[start:min(start+shortLiteralBatch, len(ids))]
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+index.pending+
			" WHERE id IN ("+placeholders(len(part))+")", part...); err != nil {
			return 0, 0, err
		}
	}
	return len(ids), lastID, nil
}

func (index shortLiteralIndex) catchUpBatch(ctx context.Context, db *sql.DB) (bool, error) {
	var hasWork bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM catalog_short_bootstrap WHERE kind=?) OR EXISTS(SELECT 1 FROM "+index.pending+")", index.kind).Scan(&hasWork); err != nil || !hasWork {
		return false, err
	}
	if err := store.WaitWALBudget(ctx, db); err != nil {
		return false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var nextID sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT next_id FROM catalog_short_bootstrap WHERE kind=?)", index.kind).Scan(&nextID); err != nil {
		return false, err
	}
	if nextID.Valid {
		query := "SELECT " + index.id + "," + index.fields + " FROM " + index.source +
			" WHERE " + index.id + ">=? ORDER BY " + index.id + " LIMIT ?"
		n, lastID, err := index.writeRows(ctx, tx, query, nextID.Int64, shortLiteralBatch)
		if err != nil {
			return false, err
		}
		if n < shortLiteralBatch || lastID == math.MaxInt64 {
			_, err = tx.ExecContext(ctx, "DELETE FROM catalog_short_bootstrap WHERE kind=?", index.kind)
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE catalog_short_bootstrap SET next_id=? WHERE kind=?", lastID+1, index.kind)
		}
		if err != nil {
			return false, err
		}
	}
	if _, _, err := index.writeRows(ctx, tx, index.pendingSelect()+" ORDER BY p.id LIMIT ?", shortLiteralBatch); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (c *Catalog) catchUpShortLiteralLoop(ctx context.Context) {
	for ctx.Err() == nil {
		worked := false
		delay := 5 * time.Second
		for _, index := range []shortLiteralIndex{shortLiteralTitle, shortLiteralAlt} {
			if c.waitForSearchBackfill != nil && !c.waitForSearchBackfill(ctx) {
				return
			}
			didWork, err := index.catchUpBatch(ctx, c.db)
			if err != nil {
				if ctx.Err() == nil {
					c.log.Warn("catalog: catch up literal search", "err", fmt.Errorf("%s: %w", index.fts, err))
				}
				continue
			}
			worked = worked || didWork
		}
		if worked {
			delay = 10 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
