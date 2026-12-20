package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "catalog_manual_plex_parts"
	store.RegisterAfter(component, "catalog", "plex_release_parts")
	store.Register(component, 1, "SELECT 1;")
	store.RegisterApply(component, 1, backfillAttachedParts)
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreSourceVersion(ctx, component) == 0 {
			return backfillAttachedParts, nil
		}
		return nil, nil
	})
}

func backfillAttachedParts(ctx context.Context, tx *sql.Tx) error {
	var after core.RatingKey
	for {
		rows, err := tx.QueryContext(ctx, `SELECT key FROM catalog_manual_sources WHERE key>? ORDER BY key LIMIT 200`, after)
		if err != nil {
			return err
		}
		var keys []core.RatingKey
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(keys) == 0 {
			return err
		}
		for _, key := range keys {
			if err := publishAttachedPartForKey(ctx, tx, key); err != nil {
				return err
			}
		}
		after = keys[len(keys)-1]
	}
}

func publishAttachedPartForKey(ctx context.Context, tx *sql.Tx, key core.RatingKey) error {
	var src core.ManualTitleSource
	err := tx.QueryRowContext(ctx, `SELECT plugin,kind,ref FROM catalog_manual_sources WHERE key=?`, key).Scan(&src.Plugin, &src.Kind, &src.Ref)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return partids.Publish(ctx, tx, key, []string{partids.AttachedReleaseID(src)})
}
