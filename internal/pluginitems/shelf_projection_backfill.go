package pluginitems

import (
	"context"
	"database/sql"
)

const shelfProjectionBackfill = "plugin_shelf_projection_backfill"

const shelfProjectionItemChunk = 32

// A new item inserted behind this cursor is already maintained by its
// triggers. Never skip locked rows, since the cursor must cover every old key.
func shelfProjectionItemPage(ctx context.Context, tx *sql.Tx, after string, lock bool) ([]string, error) {
	query := "SELECT item_ref FROM plugin_items WHERE item_ref>? ORDER BY item_ref LIMIT ?"
	if lock {
		query += " FOR SHARE"
	}
	rows, err := tx.QueryContext(ctx, query, after, shelfProjectionItemChunk)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}
