package livetv

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/store"
)

const catchUpRatingSchema = `CREATE TABLE livetv_catchup_ratings (
	label TEXT PRIMARY KEY, level INTEGER NOT NULL
);`

func init() {
	const component = "livetv_catchup_ratings"
	store.RegisterAfter(component, "livetv")
	store.Register(component, 1, catchUpRatingSchema)
	store.RegisterLocalTable(component)
	apply := func(d store.Dialect) func(context.Context, *sql.Tx) error {
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, catchUpRatingSchema); err != nil {
				return err
			}
			return backfillCatchUpRatings(ctx, tx, d)
		}
	}
	store.RegisterSQLiteApply(component, 1, apply(store.SQLite))
	store.RegisterPostgresApply(component, 1, apply(store.Postgres))
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		d := store.RestoreDialect(ctx)
		return func(ctx context.Context, tx *sql.Tx) error {
			return backfillCatchUpRatings(ctx, tx, d)
		}, nil
	})
}

func guideItemRating(d store.Dialect) string {
	if d == store.Postgres {
		return "(CAST(p.data AS json)->'item'->>'rating')"
	}
	return "json_extract(p.data,'$.item.rating')"
}

func backfillCatchUpRatings(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	rating := guideItemRating(d)
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT "+rating+" FROM livetv_programmes p WHERE "+rating+"<>''")
	if err != nil {
		return err
	}
	var labels []string
	for rows.Next() {
		var label string
		if err = rows.Scan(&label); err != nil {
			break
		}
		labels = append(labels, label)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return err
	}
	return writeCatchUpRatings(ctx, tx, labels)
}

func writeCatchUpRatings(ctx context.Context, tx *sql.Tx, labels []string) error {
	// Drive inserts in the same order for simultaneous guide imports.
	slices.Sort(labels)
	for batch := range slices.Chunk(slices.Compact(labels), 100) {
		values := make([]string, 0, len(batch))
		args := make([]any, 0, len(batch)*2)
		for _, label := range batch {
			values = append(values, "(?,?)")
			args = append(args, label, int(contentrating.EnforceLevelOf(label)))
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO livetv_catchup_ratings(label,level) VALUES "+strings.Join(values, ",")+" ON CONFLICT(label) DO NOTHING", args...); err != nil {
			return err
		}
	}
	return nil
}
