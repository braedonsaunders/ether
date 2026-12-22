package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/updater"
)

const (
	writerFloorPrefix   = "writer-floor:"
	firstWriterFloor    = "v0.4.2-beta.10"
	latestWritableFloor = firstWriterFloor
	baselineWriterFloor = writerFloorPrefix + firstWriterFloor
)

func init() {
	// The baseline has no schema or data changes. Register a future
	// incompatible migration under writerFloorPrefix with its new floor
	// and update latestWritableFloor in that change. The migration's
	// receipt then commits with the incompatible change.
	Register(baselineWriterFloor, 1, "SELECT 1")
}

// RequiresWriterFloor identifies migrations that raise the compatibility
// floor. The baseline receipt can be installed while a cluster rolls.
func RequiresWriterFloor(migration string) bool {
	return strings.HasPrefix(migration, writerFloorPrefix) && migration != baselineWriterFloor+"/1"
}

// ErrWriterVersion means this binary cannot safely write the database.
var ErrWriterVersion = errors.New("update Ether before opening this database")

func checkWriterFloor(ctx context.Context, q queryer, d Dialect) error {
	existsSQL := `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='schema_migrations')`
	if d == Postgres {
		existsSQL = `SELECT to_regclass(quote_ident(current_schema())||'.schema_migrations') IS NOT NULL`
	}
	var exists bool
	if err := q.QueryRowContext(ctx, existsSQL).Scan(&exists); err != nil || !exists {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT component FROM schema_migrations WHERE version=1 AND component LIKE 'writer-floor:%'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	minimum, err := updater.ParseVersion(latestWritableFloor)
	if err != nil {
		return err
	}
	var needed string
	for rows.Next() {
		var component string
		if err := rows.Scan(&component); err != nil {
			return err
		}
		floor := strings.TrimPrefix(component, writerFloorPrefix)
		parsed, err := updater.ParseVersion(floor)
		if err != nil {
			return fmt.Errorf("%w (invalid writer version in the migration records)", ErrWriterVersion)
		}
		if parsed.Compare(minimum) > 0 {
			minimum, needed = parsed, floor
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if needed != "" {
		return fmt.Errorf("%w (requires Ether %s or newer)", ErrWriterVersion, needed)
	}
	return nil
}
