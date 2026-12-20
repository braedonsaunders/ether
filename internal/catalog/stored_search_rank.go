package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// The stored search rank (searchImpactRank) is the ranking a stored search
// page is exact against.
//
//   - Version 1 adds the column to an existing posting table (a new one is
//     created with it) and installs the PostgreSQL functions that keep it.
//     The column and the writers come first and together: from the server's
//     first write on, every posting written carries its rank. It depends on
//     nothing, so no backfill of an earlier component can hold it back while
//     the writers already write the column.
//   - Version 2 ranks the postings written before version 1, in chunks, after
//     the server listens. Readers keep the previous ranking until it is
//     recorded (storedRankReady), and then switch in one step.
//   - Version 3 installs the writers that post a franchise's names under
//     each listed member, ranked as the member (projectStoredPostingsOf),
//     and version 4 moves the franchise postings written before it, posted
//     under the collection and unranked, in chunks after the server
//     listens. Readers keep the previous ranking until version 4 is
//     recorded.
//   - storedSearchRankOrder serves a list in rank order, also after the
//     server listens and after version 2: PostgreSQL builds an index, and
//     SQLite moves the postings into a table clustered in that order.
//     Readers do not wait for it: the same statements are exact before it,
//     and sort the gram's postings instead of reading a prefix.
const (
	storedSearchRankComponent = "catalog_search_rank"
	storedSearchRankColumn    = 1
	storedSearchRankBackfill  = 2
	storedSearchRankWriters   = 3
	storedSearchRankFranchise = 4
	storedSearchRankOrder     = "catalog_search_rank_order"
	// About 5,000 postings: a title has some 25 (the swap turn, swapBatch).
	storedSearchRankBatch = 200
)

func init() {
	store.Register(storedSearchRankComponent, storedSearchRankColumn, "")
	store.RegisterSQLiteApply(storedSearchRankComponent, storedSearchRankColumn, func(ctx context.Context, tx *sql.Tx) error {
		return addStoredSearchRankColumn(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply(storedSearchRankComponent, storedSearchRankColumn, func(ctx context.Context, tx *sql.Tx) error {
		if err := addStoredSearchRankColumn(ctx, tx, store.Postgres); err != nil {
			return err
		}
		exists, err := storedPostingTableExists(ctx, tx, store.Postgres)
		if err != nil || !exists {
			return err
		}
		// The functions that write postings name the new column.
		_, err = tx.ExecContext(ctx, postgresStoredPostingFunctions()+postgresLexiconTriggers())
		return err
	})
	store.Register(storedSearchRankComponent, storedSearchRankBackfill, "")
	store.RegisterSQLiteChunks(storedSearchRankComponent, storedSearchRankBackfill, rankStoredPostingsChunks(store.SQLite))
	store.RegisterPostgresChunks(storedSearchRankComponent, storedSearchRankBackfill, rankStoredPostingsChunks(store.Postgres))
	store.Register(storedSearchRankComponent, storedSearchRankWriters, "")
	store.RegisterSQLiteApply(storedSearchRankComponent, storedSearchRankWriters, installRankedFranchiseWriters(store.SQLite))
	store.RegisterPostgresApply(storedSearchRankComponent, storedSearchRankWriters, installRankedFranchiseWriters(store.Postgres))
	store.Register(storedSearchRankComponent, storedSearchRankFranchise, "")
	store.RegisterSQLiteChunks(storedSearchRankComponent, storedSearchRankFranchise, rankFranchisePostingsChunks(store.SQLite))
	store.RegisterPostgresChunks(storedSearchRankComponent, storedSearchRankFranchise, rankFranchisePostingsChunks(store.Postgres))

	// Version 1 orders the postings by rank: PostgreSQL builds the rank
	// index (a deferred index), SQLite moves the postings into a table
	// clustered in that order (rebuildSQLitePostings). Version 2 then drops
	// what no read uses any more: the band index, and the spelling index on
	// the word (spellings are removed by the word's signatures: since
	// version 1 of catalog_search_rank on PostgreSQL, and by a connection's
	// TEMP trigger on SQLite, sqliteTempSpellingTrigger; the move recreates
	// the posting triggers without the word delete before this drop).
	store.RegisterAfter(storedSearchRankOrder, storedLexiconComponent, storedSearchRankComponent)
	store.Register(storedSearchRankOrder, 1, storedSearchPostingRankIndex)
	store.RegisterSQLiteChunks(storedSearchRankOrder, 1, rebuildSQLitePostings)
	store.Register(storedSearchRankOrder, 2, `
DROP INDEX IF EXISTS catalog_search_postings_impact;
DROP INDEX IF EXISTS catalog_search_spellings_word;`)
}

func storedPostingTableExists(ctx context.Context, tx *sql.Tx, dialect store.Dialect) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='catalog_search_postings')`
	if dialect == store.Postgres {
		query = `SELECT to_regclass('catalog_search_postings') IS NOT NULL`
	}
	var exists bool
	err := tx.QueryRowContext(ctx, query).Scan(&exists)
	return exists, err
}

// addStoredSearchRankColumn adds the column to a posting table that was
// created without it. Adding a column with a constant default rewrites no
// row on either database.
func addStoredSearchRankColumn(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	exists, err := storedPostingTableExists(ctx, tx, dialect)
	if err != nil || !exists {
		return err
	}
	if dialect == store.Postgres {
		_, err = tx.ExecContext(ctx, `ALTER TABLE catalog_search_postings ADD COLUMN IF NOT EXISTS impact INTEGER NOT NULL DEFAULT 0`)
		return err
	}
	var has bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('catalog_search_postings') WHERE name='impact')`).Scan(&has); err != nil || has {
		return err
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE catalog_search_postings ADD COLUMN impact INTEGER NOT NULL DEFAULT 0`)
	return err
}

// rankStoredPostingsChunks ranks the postings of the next batch of titles in
// key order. A posting already ranked (written after version 1) is left
// alone. The first chunk, which an online upgrade runs before the server
// listens, does no work; each later cursor is the last title key of the
// batch before it.
func rankStoredPostingsChunks(dialect store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "start", false, nil
		}
		return rankStoredPostingsChunk(ctx, tx, dialect, cursor)
	}
}

func rankStoredPostingsChunk(ctx context.Context, tx *sql.Tx, dialect store.Dialect, cursor string) (string, bool, error) {
	exists, err := storedPostingTableExists(ctx, tx, dialect)
	if err != nil || !exists {
		// A new database creates the table with the column: every posting
		// it ever holds is written ranked.
		return "", true, err
	}
	after := int64(math.MinInt64)
	if cursor != "start" {
		if after, err = strconv.ParseInt(cursor, 10, 64); err != nil {
			return "", false, err
		}
	}
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(key) FROM (SELECT key FROM catalog_titles WHERE key>? ORDER BY key LIMIT ?) AS batch`,
		after, storedSearchRankBatch).Scan(&last); err != nil {
		return "", false, err
	}
	if !last.Valid {
		return "", true, nil
	}
	rank := "(SELECT " + searchImpactRank("t") + " FROM catalog_titles t WHERE t.key=catalog_search_postings.key)"
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_search_postings SET impact=`+rank+`
		WHERE key>? AND key<=? AND substr(gram,1,2)<>'f:' AND impact<>`+rank, after, last.Int64); err != nil {
		return "", false, err
	}
	return strconv.FormatInt(last.Int64, 10), false, nil
}

// installRankedFranchiseWriters replaces the writers of a database whose
// stored search is installed (a new one installs them with it).
func installRankedFranchiseWriters(dialect store.Dialect) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		if dialect == store.Postgres {
			exists, err := storedPostingTableExists(ctx, tx, dialect)
			if err != nil || !exists {
				return err
			}
			_, err = tx.ExecContext(ctx, postgresLexiconTriggers())
			return err
		}
		var installed bool
		if err := tx.QueryRowContext(ctx, sqliteStoredLexiconInstalled).Scan(&installed); err != nil || !installed {
			return err
		}
		_, err := tx.ExecContext(ctx, sqliteLexiconLegacyTriggerDrops+
			"DROP TRIGGER IF EXISTS catalog_search_franchise_member_update;\n"+
			sqliteStoredPostingTriggers+sqliteLexiconTriggers())
		return err
	}
}

// storedFranchiseMoveBatch is how many collections one chunk moves: a
// listed franchise has a handful of members and names.
const storedFranchiseMoveBatch = 100

// rankFranchisePostingsChunks moves the franchise postings written before
// version 3, a batch of collections at a time: their postings under the
// collection (kind ”) leave, and the franchise's members get theirs. A
// collection whose franchise is gone has no members to post. The first
// chunk, which an online upgrade runs before the server listens, does no
// work.
func rankFranchisePostingsChunks(dialect store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "start", false, nil
		}
		exists, err := storedPostingTableExists(ctx, tx, dialect)
		if err != nil || !exists {
			return "", true, err
		}
		collation := ""
		if dialect == store.Postgres {
			collation = postgresLexemeCollation
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT key FROM catalog_search_postings
			WHERE gram`+collation+`>='f:' AND gram`+collation+`<'f;' AND kind='' ORDER BY key LIMIT ?`, storedFranchiseMoveBatch)
		if err != nil {
			return "", false, err
		}
		var ids []string
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return "", false, err
			}
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		if err := rows.Close(); err != nil {
			return "", false, err
		}
		if len(ids) == 0 {
			return "", true, nil
		}
		keys := " IN (" + strings.Join(ids, ",") + ")"
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_search_postings WHERE key`+keys+
			` AND gram`+collation+`>='f:' AND gram`+collation+`<'f;' AND kind=''`); err != nil {
			return "", false, err
		}
		remove, upsert := storedPostingsChanges("", keys, projectStoredPostings(keys, "catalog_search_lexemes n",
			orderedJoinFor(dialect)+"catalog_titles t ON t.key=n.key", true, dialect == store.Postgres), true, dialect == store.Postgres)
		for _, statement := range []string{remove, upsert} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return "", false, err
			}
		}
		return "next", false, nil
	}
}

const storedRankReadyKey = "catalog:stored-search-rank-ready"

// storedRankReady reports whether every posting carries its stored rank, so
// a stored search page ranks by it. One request reads one answer: its pages
// and counts never mix the two rankings. Yes is remembered.
func (c *Catalog) storedRankReady(ctx context.Context) bool {
	if ready, ok := reqmemo.Lookup[bool](ctx, storedRankReadyKey); ok {
		return ready
	}
	ready, _ := reqmemo.Do(ctx, storedRankReadyKey, func() (bool, error) {
		if c.storedRankDone.Load() {
			return true, nil
		}
		applied, err := store.Applied(ctx, c.db, storedSearchRankComponent, storedSearchRankFranchise)
		if err != nil || !applied {
			// Not yet (or not readable now): the previous ranking.
			return false, nil
		}
		c.storedRankDone.Store(true)
		return true, nil
	})
	return ready
}

// Moving the SQLite postings into their rank-ordered table.
//
// The old table is a rowid table with three indexes: (gram,key), (key,gram,
// tier) and (gram,band DESC,tier,key,kind,year). The new one is clustered on
// (gram,tier,impact DESC,key) with one unique (key,gram) index. The move
// follows the online rules, one bounded writer turn per chunk:
//
//  1. "start" creates the new table (catalog_search_postings_next) and
//     triggers on the old one that keep it current.
//  2. "copy:<rowid>" chunks copy the old table in rowid order.
//  3. "exchange" drops the triggers, renames the old table to
//     catalog_search_postings_retired and the new one to
//     catalog_search_postings, puts the posting triggers on it and gives it
//     statistics from the old table's. Readers and writers name the table,
//     so they move with the rename, in one transaction.
//  4. "retire" chunks empty the retired table, and the last drops it.
//
// Reads are answered from the old table until the exchange, from the new
// one after it: the same rows either way.
const (
	postingsNext    = "catalog_search_postings_next"
	postingsRetired = "catalog_search_postings_retired"
	postingsBatch   = 5000
	postingsColumns = "gram,tier,impact,key,kind,year,undated,band"
	// A retired row leaves the table and three indexes, the key index in
	// an order unrelated to the rowid's: about a page of log per row. A
	// thousand rows change about as many entries as a copy chunk.
	postingsRetireBatch = 1000
)

func postingsSyncTriggers() string {
	values := "NEW.gram,NEW.tier,NEW.impact,NEW.key,NEW.kind,NEW.year,NEW.undated,NEW.band"
	upsert := "INSERT INTO " + postingsNext + "(" + postingsColumns + ") VALUES(" + values + `)
 ON CONFLICT(key,gram) DO UPDATE SET tier=excluded.tier,impact=excluded.impact,kind=excluded.kind,
 year=excluded.year,undated=excluded.undated,band=excluded.band;`
	remove := "DELETE FROM " + postingsNext + " WHERE key=OLD.key AND gram=OLD.gram;"
	return `
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_next_insert AFTER INSERT ON catalog_search_postings BEGIN
 ` + upsert + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_next_update AFTER UPDATE ON catalog_search_postings BEGIN
 ` + remove + `
 ` + upsert + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_next_delete AFTER DELETE ON catalog_search_postings BEGIN
 ` + remove + `
END;`
}

const postingsDropTriggers = `
DROP TRIGGER IF EXISTS catalog_search_postings_next_insert;
DROP TRIGGER IF EXISTS catalog_search_postings_next_update;
DROP TRIGGER IF EXISTS catalog_search_postings_next_delete;
DROP TRIGGER IF EXISTS catalog_search_postings_insert;
DROP TRIGGER IF EXISTS catalog_search_postings_delete;
DROP TRIGGER IF EXISTS catalog_search_postings_change_kind;`

func sqliteTableSQL(ctx context.Context, tx *sql.Tx, name string) (string, error) {
	var ddl sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=?`, name).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return ddl.String, err
}

func rebuildSQLitePostings(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	switch {
	case cursor == "":
		// The first chunk, run before the server listens, does no work.
		return "start", false, nil
	case cursor == "start":
		ddl, err := sqliteTableSQL(ctx, tx, "catalog_search_postings")
		if err != nil {
			return "", false, err
		}
		retired, err := sqliteTableSQL(ctx, tx, postingsRetired)
		if err != nil {
			return "", false, err
		}
		if ddl == "" || strings.Contains(strings.ToUpper(ddl), "WITHOUT ROWID") {
			if retired != "" {
				return "retire", false, nil
			}
			// A new database creates the table in this order.
			return "", true, nil
		}
		if _, err := tx.ExecContext(ctx, sqliteSearchPostingTable(postingsNext, "catalog_search_postings_entry")+postingsSyncTriggers()); err != nil {
			return "", false, err
		}
		return "copy:0", false, nil
	case strings.HasPrefix(cursor, "copy:"):
		after, err := strconv.ParseInt(strings.TrimPrefix(cursor, "copy:"), 10, 64)
		if err != nil {
			return "", false, err
		}
		var last sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(rowid) FROM (SELECT rowid FROM catalog_search_postings WHERE rowid>? ORDER BY rowid LIMIT ?)`,
			after, postingsBatch).Scan(&last); err != nil {
			return "", false, err
		}
		if !last.Valid {
			return "exchange", false, nil
		}
		// A row a trigger already wrote holds the same values.
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+postingsNext+`(`+postingsColumns+`) SELECT `+postingsColumns+
			` FROM catalog_search_postings WHERE rowid>? AND rowid<=? ORDER BY rowid ON CONFLICT DO NOTHING`, after, last.Int64); err != nil {
			return "", false, err
		}
		return "copy:" + strconv.FormatInt(last.Int64, 10), false, nil
	case cursor == "exchange":
		if err := exchangeSQLitePostings(ctx, tx); err != nil {
			return "", false, err
		}
		return "retire", false, nil
	case cursor == "retire" || strings.HasPrefix(cursor, "retire:"):
		// Each chunk names the next, so every chunk advances the cursor.
		done, _ := strconv.ParseInt(strings.TrimPrefix(cursor, "retire:"), 10, 64)
		ddl, err := sqliteTableSQL(ctx, tx, postingsRetired)
		if err != nil || ddl == "" {
			return "", err == nil, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM `+postingsRetired+` WHERE rowid IN (SELECT rowid FROM `+postingsRetired+` LIMIT ?)`, postingsRetireBatch)
		if err != nil {
			return "", false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 0 {
			return "retire:" + strconv.FormatInt(done+1, 10), false, err
		}
		_, err = tx.ExecContext(ctx, `DROP TABLE `+postingsRetired)
		return "", err == nil, err
	}
	return "", false, fmt.Errorf("catalog: unknown posting move cursor %q", cursor)
}

// exchangeSQLitePostings puts the new posting table in the old one's place.
// legacy_alter_table keeps the renames from rewriting the triggers of other
// tables that name catalog_search_postings: they name the new table after.
func exchangeSQLitePostings(ctx context.Context, tx *sql.Tx) (err error) {
	stats, err := postingsStatistics(ctx, tx)
	if err != nil {
		return err
	}
	var legacy int
	if err := tx.QueryRowContext(ctx, `PRAGMA legacy_alter_table`).Scan(&legacy); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA legacy_alter_table=ON`); err != nil {
		return err
	}
	defer func() {
		if _, rerr := tx.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA legacy_alter_table=%d`, legacy)); err == nil {
			err = rerr
		}
	}()
	if _, err := tx.ExecContext(ctx, postingsDropTriggers+`
ALTER TABLE catalog_search_postings RENAME TO `+postingsRetired+`;
ALTER TABLE `+postingsNext+` RENAME TO catalog_search_postings;
`+sqliteStoredPostingTriggers); err != nil {
		return err
	}
	return installPostingsStatistics(ctx, tx, stats)
}

// postingsStatistics derives the new table's sqlite_stat1 rows from the old
// table's, so the planner does not meet it without statistics. Rows per
// gram come from the old (gram,key) index; a tier holds about half of a
// gram's postings and a rank about a twentieth.
func postingsStatistics(ctx context.Context, tx *sql.Tx) (map[string]string, error) {
	var has bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_stat1')`).Scan(&has); err != nil || !has {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT idx,stat FROM sqlite_stat1 WHERE tbl='catalog_search_postings'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var perGram, perKey, total int64
	for rows.Next() {
		var idx sql.NullString
		var stat string
		if err := rows.Scan(&idx, &stat); err != nil {
			return nil, err
		}
		fields := strings.Fields(stat)
		if len(fields) < 2 {
			continue
		}
		n, _ := strconv.ParseInt(fields[0], 10, 64)
		first, _ := strconv.ParseInt(fields[1], 10, 64)
		total = max(total, n)
		switch idx.String {
		case "sqlite_autoindex_catalog_search_postings_1":
			perGram = first
		case "catalog_search_postings_key":
			perKey = first
		}
	}
	if err := rows.Err(); err != nil || total == 0 || perGram == 0 || perKey == 0 {
		return nil, err
	}
	return map[string]string{
		"sqlite_autoindex_catalog_search_postings_1": fmt.Sprintf("%d %d %d %d 1", total, perGram, max(1, perGram/2), max(1, perGram/20)),
		"catalog_search_postings_entry":              fmt.Sprintf("%d %d 1", total, perKey),
	}, nil
}

func installPostingsStatistics(ctx context.Context, tx *sql.Tx, stats map[string]string) error {
	if len(stats) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_stat1 WHERE tbl IN ('catalog_search_postings',?,?)`, postingsRetired, postingsNext); err != nil {
		return err
	}
	for idx, stat := range stats {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl,idx,stat) VALUES('catalog_search_postings',?,?)`, idx, stat); err != nil {
			return err
		}
	}
	return nil
}
