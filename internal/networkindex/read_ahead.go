package networkindex

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A series that joins or leaves a list is written into the networks of that list by the
// write itself (RegisterScope), which reads what it needs of each series on its way: up to
// five pages from as many places of the file. On SQLite nobody else can save meanwhile.
var readAheadOfMember = []string{
	"SELECT COUNT(s.studio) FROM json_each(?) k CROSS JOIN catalog_studios s ON s.key=k.value",
	"SELECT COUNT(g.genre) FROM json_each(?) k CROSS JOIN catalog_genres g ON g.key=k.value",
	"SELECT COUNT(w.keyword) FROM json_each(?) k CROSS JOIN catalog_keywords w ON w.key=k.value",
	"SELECT COUNT(c.country) FROM json_each(?) k CROSS JOIN catalog_countries c ON c.key=k.value",
	"SELECT COUNT(*) FROM json_each(?) k CROSS JOIN network_index_links l ON l.key=k.value",
	"SELECT SUM(m.popularity) FROM json_each(?) k CROSS JOIN network_index_members m ON m.key=k.value",
	"SELECT COUNT(*) FROM json_each(?) k CROSS JOIN network_index_keyword_members m ON m.key=k.value",
	"SELECT COUNT(*) FROM json_each(?) k CROSS JOIN network_index_rule_facts f ON f.key=k.value",
	"SELECT SUM(f.year) FROM json_each(?) k CROSS JOIN network_index_facets f ON f.key=k.value",
	// A page that has no room for another entry is divided, and its neighbours are read for
	// that. A page has room for about 80 of these.
	`SELECT SUM((SELECT COUNT(*) FROM (SELECT 1 FROM network_index_facets f WHERE f.key<k.value ORDER BY f.key DESC LIMIT 80))
		+(SELECT COUNT(*) FROM (SELECT 1 FROM network_index_facets f WHERE f.key>k.value ORDER BY f.key LIMIT 80)))
		FROM json_each(?) k`,
}

// ReadAhead reads what a write that adds series to a list, or takes them out, will read of
// them. After it the pages are in memory, and the write holds the database for a moment
// only. Whatever can't be read is left to the write.
func ReadAhead(ctx context.Context, db *sql.DB, series []core.RatingKey) {
	if store.DialectOf(db) != store.SQLite {
		return // a write there keeps nobody else from saving
	}
	for _, query := range readAheadOfMember {
		store.ReadPages(ctx, db, query, series)
	}
}
