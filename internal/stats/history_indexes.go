package stats

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// Keep index membership independent of the failure badge shown on each row.
// SQLite requires the same predicate in the query and in a forced partial
// index. Delivery already covers every adapter row with bytes and every row
// with a picture, so failure classification for those rows cannot change
// index membership.
const historyRecorded = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ((start_failed=1 AND pictured=0) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0)) OR error<>''))`

func init() {
	const recordedByStart = `
CREATE INDEX stats_history_totals_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;
`
	const refusedByStart = `CREATE INDEX stats_history_refused_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRefused + `;`
	const recordedByViewer = `
CREATE INDEX stats_history_totals_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRecorded + `;
`
	const refusedByViewer = `CREATE INDEX stats_history_refused_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRefused + `;`
	const byStart = recordedByStart + refusedByStart
	const byViewer = recordedByViewer + refusedByViewer
	// Each index reads every play, seconds with a million of them. PostgreSQL builds these
	// after the server listens by itself; SQLite in the step below, with those of /31 and /34.
	store.Register("stats", 30, `SELECT 1;`)
	store.RegisterDialect("stats", 30, store.Postgres, byStart)
	store.Register("stats", 32, `SELECT 1;`)
	store.RegisterDialect("stats", 32, store.Postgres, byViewer)

	// Fresh databases of the first betas have these indexes with another predicate under
	// the same steps. They get them anew after the server listens; everybody else has had
	// them since v0.4.1 and keeps them.
	var sqlite, postgres strings.Builder
	sqlite.WriteString(byStart + byViewer)
	postgres.WriteString(recordedByStart + recordedByViewer)
	for _, dim := range historyDimensions {
		create := `CREATE INDEX stats_history_search_` + dim.name + ` ON stats_plays(` + dim.expression("") + `,started DESC`
		sqlite.WriteString(create + `,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;`)
		sqlite.WriteString(`CREATE INDEX stats_history_search_` + dim.name + `_refused ON stats_plays(` + dim.expression("") + `,started DESC,user_id,watched_ms,completed) WHERE ` + historyRefused + `;`)
		postgres.WriteString(create + `) INCLUDE (user_id,watched_ms,completed) WHERE ` + historyRecorded + `;`)
	}
	// On SQLite /39 drops the stale ones, which reads no plays, and the step behind the
	// start builds what is missing. Its drops are not declared (RegisterSQLiteSchemaChanges):
	// no step before it builds any.
	store.Register("stats", 39, "SELECT 1;")
	store.RegisterSQLiteApply("stats", 39, dropStaleHistoryIndexes)
	const component = "stats_history_indexes"
	store.RegisterAfterVersion(component, 1, "stats", 39)
	store.Register(component, 1, strings.ReplaceAll(sqlite.String(), "CREATE INDEX ", "CREATE INDEX IF NOT EXISTS "))
	// PostgreSQL replaces a stale one while it still serves.
	var replace strings.Builder
	for _, name := range historyRecordedIndexes() {
		replace.WriteString("DROP INDEX IF EXISTS " + name + ";")
	}
	store.RegisterDialect(component, 1, store.Postgres, replace.String()+postgres.String())
	store.RegisterPostgresIndexReplacementCheck(component, 1, func(ctx context.Context, q store.Querier, name string) (bool, error) {
		var definition sql.NullString
		err := q.QueryRowContext(ctx, `SELECT pg_get_indexdef(to_regclass(?))`, name).Scan(&definition)
		// It has a spelling of its own. The first betas' predicate asks for the protocol too.
		return definition.Valid && !strings.Contains(definition.String, "client_protocol"), err
	})
}

// historyIndexNames are all that the history names on SQLite.
func historyIndexNames() []string {
	names := append(historyRecordedIndexes(), "stats_history_refused_by_start", "stats_history_refused_by_viewer")
	for _, dim := range historyDimensions {
		names = append(names, `stats_history_search_`+dim.name+`_refused`)
	}
	return names
}

func historyRecordedIndexes() []string {
	names := []string{"stats_history_totals_by_start", "stats_history_totals_by_viewer"}
	for _, dim := range historyDimensions {
		names = append(names, `stats_history_search_`+dim.name)
	}
	return names
}

// dropStaleHistoryIndexes drops those that are defined with another predicate.
func dropStaleHistoryIndexes(ctx context.Context, tx *sql.Tx) error {
	for _, name := range historyRecordedIndexes() {
		var definition string
		err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&definition)
		if errors.Is(err, sql.ErrNoRows) || err == nil && strings.HasSuffix(strings.TrimSpace(definition), ` WHERE `+historyRecorded) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DROP INDEX `+name); err != nil {
			return err
		}
	}
	return nil
}

// historyIndexed reports whether SQLite has every index that the history names. Without
// one it finds its own way, until the index is built.
func (s *Service) historyIndexed(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) bool {
	if s.historyIndexesThere.Load() {
		return true
	}
	names := historyIndexNames()
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	var there int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name IN (?`+strings.Repeat(",?", len(names)-1)+`)`, args...).Scan(&there)
	if err != nil || there != len(names) {
		return false
	}
	s.historyIndexesThere.Store(true)
	return true
}
