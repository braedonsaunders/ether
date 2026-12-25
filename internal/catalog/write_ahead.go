package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Reading before the turn.
//
// SQLite has one writer, and a title that a sync brings again reads from a dozen places
// before it is known that nothing has changed. On a slow disk each place costs a seek, and
// everybody who saved something waited for them. So a background chunk reads the same
// pages before it asks for the writer. The turn finds them in memory. What it needs
// besides it reads itself, so nothing here can make a write wrong, and an error is left to
// the write.

// savedTitle is what a chunk is about to write of a title.
type savedTitle struct {
	key                  core.RatingKey
	title, originalTitle string // "" to leave them
	year                 int    // 0 to leave it
	popularity           float64
	votes                int // below 0 to leave them
}

func savedAs(t core.Title) savedTitle {
	return savedTitle{key: t.Key, title: t.Title, originalTitle: t.OriginalTitle, year: t.Year, popularity: t.Popularity, votes: t.VoteCount}
}

func (c *Catalog) readTitlesAhead(ctx context.Context, titles []savedTitle) {
	if len(titles) == 0 || !store.SQLiteBackgroundWriter(ctx) || store.DialectOf(c.db) != store.SQLite {
		return
	}
	in := func(n int) string { return "(" + placeholders(n) + ")" }
	keys := make([]any, len(titles))
	saved := make(map[core.RatingKey]savedTitle, len(titles))
	for i, t := range titles {
		keys[i] = int64(t.key)
		saved[t.key] = t
	}
	db := store.WorkDB(ctx, c.db)
	rows, err := db.QueryContext(ctx, `SELECT key,title,original_title,year,popularity,vote_count FROM catalog_titles WHERE key IN `+in(len(keys)), keys...)
	if err != nil {
		return
	}
	defer rows.Close()
	var stored, moved []any
	for rows.Next() {
		var had savedTitle
		if err := rows.Scan(&had.key, &had.title, &had.originalTitle, &had.year, &had.popularity, &had.votes); err != nil {
			return
		}
		stored = append(stored, int64(had.key))
		now := saved[had.key]
		if now.votes < 0 {
			now.votes = had.votes
		}
		if now.title != "" && now.title != had.title || now.originalTitle != "" && now.originalTitle != had.originalTitle || now.year != 0 && now.year != had.year ||
			quantizeSearchImpactRank(now.popularity, now.votes) != quantizeSearchImpactRank(had.popularity, had.votes) {
			moved = append(moved, int64(had.key))
		}
	}
	rows.Close()
	if rows.Err() != nil || len(stored) == 0 {
		return
	}
	if titles[0].votes >= 0 {
		var args []any
		var parts []string
		for _, table := range []string{"catalog_release_names", "catalog_genres", "catalog_keywords", "catalog_alt_titles", "catalog_studios", "catalog_countries", "catalog_title_overrides"} {
			parts = append(parts, `SELECT COUNT(*) AS n FROM `+table+` WHERE key IN `+in(len(stored)))
			args = append(args, stored...)
		}
		readAhead(ctx, db, `SELECT SUM(n) FROM (`+strings.Join(parts, " UNION ALL ")+`)`, args)
	}
	if len(moved) > 0 {
		// Each entry of these in the search moves. year is only in the entry itself.
		readAhead(ctx, db, `SELECT SUM(year) FROM catalog_search_postings WHERE key IN `+in(len(moved)), moved)
	}
}

func readAhead(ctx context.Context, db *sql.DB, query string, args []any) {
	var n sql.NullInt64
	_ = db.QueryRowContext(ctx, query, args...).Scan(&n)
}
