package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Numeric facet upgrades and collection rating keys occupy versions 61–71.
const titleRankProjectionVersion = 72

func init() {
	store.Register("pluginitems", titleRankProjectionVersion, "SELECT 1;")
	store.RegisterSQLiteApply("pluginitems", titleRankProjectionVersion, backfillTitleRankProjection(store.SQLite))
	store.RegisterPostgresApply("pluginitems", titleRankProjectionVersion, backfillTitleRankProjection(store.Postgres))
}

func titleRankProjection(item core.KindItem) (displayLevel, ratingKind, index, disc int) {
	index, _ = extractIndexAndDisplay(item)
	rating := ItemContentRating(item.Fields)
	parsed := contentrating.Parse(rating)
	switch {
	case rating == "" || contentrating.IsNotRated(rating):
		ratingKind = 0
	case parsed.Country == "US":
		ratingKind = 1
	default:
		ratingKind = 2
	}
	return int(parsed.Level), ratingKind, index, max(1, extractDiscNumber(item))
}

func backfillTitleRankProjection(d store.Dialect) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		columns := []struct{ name, declaration string }{
			{"browse_display_level", "INTEGER NOT NULL DEFAULT 0"},
			{"browse_rating_kind", "INTEGER NOT NULL DEFAULT 0"},
			{"browse_item_index", "BIGINT NOT NULL DEFAULT 0"},
			{"browse_disc", "BIGINT NOT NULL DEFAULT 1"},
		}
		for _, col := range columns {
			if hasColumnTx(ctx, tx, d, "plugin_items", col.name) {
				continue
			}
			if _, err := tx.ExecContext(ctx, "ALTER TABLE plugin_items ADD COLUMN "+col.name+" "+col.declaration); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS plugin_items_viewer_rating ON plugin_items(library_id, rating_level) WHERE rating_level>0"); err != nil {
			return err
		}
		return populateTitleRankProjection(ctx, tx, d)
	}
}

func populateTitleRankProjection(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	var after int64
	for {
		rows, err := tx.QueryContext(ctx, `SELECT seq, idx, fields, hints, browse_display_level, browse_rating_kind, browse_item_index, browse_disc
			FROM plugin_items WHERE seq>? ORDER BY seq LIMIT 500`, after)
		if err != nil {
			return err
		}
		type row struct {
			seq                      int64
			disc, level, kind, index int
		}
		var batch []row
		read := 0
		for rows.Next() {
			read++
			var old row
			var item core.KindItem
			var fields, hints string
			if err := rows.Scan(&old.seq, &item.Index, &fields, &hints, &old.level, &old.kind, &old.index, &old.disc); err != nil {
				rows.Close()
				return err
			}
			_ = json.Unmarshal([]byte(fields), &item.Fields)
			item.Hints = json.RawMessage(hints)
			next := row{seq: old.seq}
			next.level, next.kind, next.index, next.disc = titleRankProjection(item)
			if next != old {
				batch = append(batch, next)
			}
			after = old.seq
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if d == store.Postgres && len(batch) != 0 {
			var query strings.Builder
			query.WriteString(`UPDATE plugin_items AS p
SET browse_display_level=v.level,browse_rating_kind=v.kind,browse_item_index=v.idx,browse_disc=v.disc
FROM (VALUES `)
			args := make([]any, 0, 5*len(batch))
			for _, r := range batch {
				if len(args) != 0 {
					query.WriteByte(',')
				}
				query.WriteString("(CAST(? AS BIGINT),CAST(? AS INTEGER),CAST(? AS INTEGER),CAST(? AS BIGINT),CAST(? AS BIGINT))")
				args = append(args, r.seq, r.level, r.kind, r.index, r.disc)
			}
			query.WriteString(") AS v(seq,level,kind,idx,disc) WHERE p.seq=v.seq")
			if _, err := tx.ExecContext(ctx, query.String(), args...); err != nil {
				return err
			}
		} else {
			for _, r := range batch {
				if _, err := tx.ExecContext(ctx, "UPDATE plugin_items SET browse_display_level=?,browse_rating_kind=?,browse_item_index=?,browse_disc=? WHERE seq=?", r.level, r.kind, r.index, r.disc, r.seq); err != nil {
					return err
				}
			}
		}
		if read < 500 {
			return nil
		}
	}
}
