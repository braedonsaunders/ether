package stats

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const byStart = `
CREATE INDEX stats_history_totals_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;
CREATE INDEX stats_history_refused_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRefused + `;`
	const byViewer = `
CREATE INDEX stats_history_totals_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRecorded + `;
CREATE INDEX stats_history_refused_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRefused + `;`
	store.Register("stats", 30, byStart+byViewer)
	store.RegisterDialect("stats", 30, store.Postgres, byStart)
	store.Register("stats", 32, `SELECT 1;`)
	store.RegisterDialect("stats", 32, store.Postgres, byViewer)

	// v0.4.2-beta.1 changed historyRecorded after v0.4.1 had built these
	// indexes. SQLite refuses INDEXED BY when a partial index's condition does
	// not cover the query, and PostgreSQL stops using the index.
	store.Register("stats", 36, rebuildHistoryRecordedIndexes(store.SQLite))
	store.RegisterDialect("stats", 36, store.Postgres, rebuildHistoryRecordedIndexes(store.Postgres))
}

// rebuildHistoryRecordedIndexes recreates every index whose condition is
// historyRecorded. Any later change to historyRecorded needs a new migration
// that runs it again.
func rebuildHistoryRecordedIndexes(d store.Dialect) string {
	var b strings.Builder
	rebuild := func(name, definition string) {
		b.WriteString(`DROP INDEX IF EXISTS ` + name + `;` + "\n" +
			`CREATE INDEX ` + name + ` ON stats_plays(` + definition + ` WHERE ` + historyRecorded + `;` + "\n")
	}
	rebuild(`stats_history_totals_by_start`, `started,user_id,watched_ms,completed)`)
	rebuild(`stats_history_totals_by_viewer`, `user_id,started,watched_ms,completed)`)
	for _, dim := range historyDimensions {
		definition := dim.expression("") + `,started DESC`
		if d == store.Postgres {
			definition += `) INCLUDE (user_id,watched_ms,completed)`
		} else {
			definition += `,user_id,watched_ms,completed)`
		}
		rebuild(`stats_history_search_`+dim.name, definition)
	}
	return b.String()
}
