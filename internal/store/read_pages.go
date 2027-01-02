package store

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
)

// readPagesAtOnce is how many titles one such read is for. A long read keeps SQLite from
// cutting its change log.
const readPagesAtOnce = 100

// ReadPages runs query for keys, a few at a time, so that its pages are in memory for a
// write that comes after it. Its answer is of no interest, nor is a failure: the write
// reads those pages itself then. query binds one JSON array of keys.
func ReadPages(ctx context.Context, db *sql.DB, query string, keys []core.RatingKey) {
	for len(keys) > 0 {
		n := min(len(keys), readPagesAtOnce)
		_, arg := IntegerKeyRows(SQLite, keys[:n])
		var sum any
		if err := db.QueryRowContext(ctx, SQLiteOnly+query, arg).Scan(&sum); err != nil {
			return
		}
		keys = keys[n:]
		core.NoteProgress(ctx, 0) // it is slow and not stuck
	}
}
