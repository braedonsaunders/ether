package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// titlesOfList is what the save of a list reads of every title in it: when it was released,
// and when it could first be seen at home or was first broadcast.
var titlesOfList = []string{
	`SELECT SUM(t.content_rating_rank+t.browsable+t.release_known+t.released_ts+t.adult+t.year+t.popularity+t.rating)
		FROM json_each(?) k CROSS JOIN catalog_titles t ON t.key=k.value`,
	`SELECT SUM(h.checked+h.earliest_ts) FROM json_each(?) k CROSS JOIN catalog_home_release h ON h.key=k.value`,
	`SELECT SUM(a.aired_at) FROM json_each(?) k CROSS JOIN catalog_show_aired a ON a.key=k.value`,
}

// ReadAheadOfList reads what the save of a list with these titles will read of them. After
// it the pages are in memory, and the save holds the database for a moment only. Whatever
// can't be read is left to the save.
func ReadAheadOfList(ctx context.Context, db *sql.DB, titles []core.RatingKey) {
	if store.DialectOf(db) != store.SQLite {
		return // a write there keeps nobody else from saving
	}
	for _, query := range titlesOfList {
		store.ReadPages(ctx, db, query, titles)
	}
}
