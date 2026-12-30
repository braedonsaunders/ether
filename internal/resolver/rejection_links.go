package resolver

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Rejections stored before RejectRelease dropped links still hold them. This
// step takes them out after the server listens, one bounded range at a time.
func init() {
	store.Register("resolver", 33, store.BackfillPending(rejectionLinksBackfill))
	store.RegisterBackfill(rejectionLinksBackfill, "resolver", 33, rejectionLinksChunk, rejectionLinksChunk)
}

const rejectionLinksBackfill = "resolver_rejection_links_backfill"

// rejectionLinkRows is the most rejections one chunk reads.
const rejectionLinkRows = 500

func rejectionLinksChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	r, err := store.NextKeyRange(ctx, tx, "resolver_rejected", "r", "rating_key,release_id", cursor, rejectionLinkRows)
	if err != nil {
		return "", false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.rating_key, r.release_id, r.release_json FROM resolver_rejected r WHERE `+r.Where, r.Args...)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	type row struct {
		key            int64
		id, was, clean string
	}
	var clean []row
	for rows.Next() {
		var v row
		if err := rows.Scan(&v.key, &v.id, &v.was); err != nil {
			return "", false, err
		}
		var rel core.Release
		// A row that does not read is one nothing can use: its links go with it.
		if json.Unmarshal([]byte(v.was), &rel) != nil {
			rel = core.Release{ID: v.id}
		}
		raw, err := json.Marshal(rel.WithoutLinks())
		if err != nil {
			return "", false, err
		}
		if v.clean = string(raw); v.clean != v.was {
			clean = append(clean, v)
		}
	}
	if err := rows.Close(); err != nil {
		return "", false, err
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	for _, v := range clean {
		// A verdict written since the read is already without links.
		if _, err := tx.ExecContext(ctx, `UPDATE resolver_rejected SET release_json=? WHERE rating_key=? AND release_id=? AND release_json=?`, v.clean, v.key, v.id, v.was); err != nil {
			return "", false, err
		}
	}
	return r.Next, r.Last, nil
}
