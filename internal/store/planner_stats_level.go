package store

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"
)

// One number of rows for a table.
//
// Every full index of a table has a row for each of the table's, so sqlite_stat1 begins
// each of them with the same number when ANALYZE read the whole table. An index built
// later is analysed alone (CreateIndexAnalyzed, analyseNewIndexes), and then its number is
// today's beside those of the day the table was last analysed. SQLite takes the table's
// size from one of them and the cost of a walk through an index from that index's own. In
// a library that had grown from 138,000 titles to 3.9 million it held a walk through all
// of an old index, and a sort, for cheaper than the few rows after a key: every read of
// the table in the order of its key took up to a second instead of a fraction of a
// millisecond.
//
// Which number is right matters far less than that it is one. levelRowCounts gives a
// table's full indexes the largest, which is that of the index analysed last in all but a
// library that shrank. How many rows share a value grows with it: an old index that
// claimed 35,000 titles of a type where there are a million was read whole as well. Of a
// value that is new with each title, such as a series' key, that says too many, and those
// indexes are still the shortest way by far. An index whose number was less than half
// says what it was after a word SQLite passes over, and the next refresh analyses its
// table in full (levelledTables).

// levelledMark precedes the number of rows an index had been analysed with.
const levelledMark = " was="

// levelRowCounts gives the full indexes of table, or of each table for "", one number of
// rows where they differ, and reports whether it wrote. It reads no row of a table. The
// connection of tx has loaded what it wrote; the others need a schema change to do so
// (reloadStatistics, or an index made in tx).
func levelRowCounts(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var recorded bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_stat1')`).Scan(&recorded); err != nil || !recorded {
		return false, err
	}
	// A WITHOUT ROWID table's key goes by the name of the table.
	rows, err := tx.QueryContext(ctx, `WITH counted AS MATERIALIZED (
 SELECT s.rowid AS id, s.tbl, s.stat, CAST(s.stat AS INTEGER) AS n FROM main.sqlite_stat1 s
 WHERE (?='' OR s.tbl=?) AND CAST(s.stat AS INTEGER)>0
  AND (s.idx=s.tbl OR EXISTS(SELECT 1 FROM pragma_index_list(s.tbl,'main') i WHERE i.name=s.idx AND i.partial=0))
), most AS MATERIALIZED (SELECT tbl, MAX(n) AS n FROM counted GROUP BY tbl)
SELECT c.id, c.stat, c.n, m.n FROM counted c JOIN most m ON m.tbl=c.tbl WHERE c.n<m.n`, table, table)
	if err != nil {
		return false, err
	}
	levelled := map[int64]string{}
	for rows.Next() {
		var id, was, now int64
		var stat string
		if err := rows.Scan(&id, &stat, &was, &now); err != nil {
			rows.Close()
			return false, err
		}
		levelled[id] = levelledStat(stat, was, now)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(levelled) == 0 {
		return false, err
	}
	for id, stat := range levelled {
		if _, err := tx.ExecContext(ctx, `UPDATE main.sqlite_stat1 SET stat=? WHERE rowid=?`, stat, id); err != nil {
			return false, err
		}
	}
	// ANALYZE of the index-less schema table loads them on this connection.
	_, err = tx.ExecContext(ctx, `ANALYZE sqlite_schema`)
	return err == nil, err
}

// levelledStat is stat, recorded for was rows, for now rows. A value that no two rows
// share stays one.
func levelledStat(stat string, was, now int64) string {
	words := strings.Fields(stat)
	for i, word := range words {
		n, err := strconv.ParseInt(word, 10, 64)
		switch {
		case err != nil: // one of SQLite's own words, or the mark
		case i == 0:
			words[i] = strconv.FormatInt(now, 10)
		case n > 1:
			words[i] = strconv.FormatInt(int64(math.Ceil(float64(n)*float64(now)/float64(was))), 10)
		}
	}
	stat = strings.Join(words, " ")
	if was < now/2 && !strings.Contains(stat, levelledMark) {
		stat += levelledMark + strconv.FormatInt(was, 10)
	}
	return stat
}

// levelStatistics is levelRowCounts for every connection of db, at a start: an earlier
// Ether, or a tool of the owner's, left what it left.
func levelStatistics(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	wrote, err := levelRowCounts(ctx, tx, "")
	if err != nil || !wrote {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	storeLog().Info("store: the planner's statistics counted the rows of a table differently, and have one count now")
	return reloadStatistics(ctx, conn)
}

// levelledTables are the tables with an index that levelRowCounts gave more than twice the
// rows it was analysed with. How its values are spread was recorded back then too.
func levelledTables(ctx context.Context, q queryer) ([]string, error) {
	var recorded bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_stat1')`).Scan(&recorded); err != nil || !recorded {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT tbl FROM main.sqlite_stat1 WHERE instr(stat,?)>0 ORDER BY tbl`, levelledMark)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			return nil, err
		}
		out = append(out, table)
	}
	return out, rows.Err()
}

// StatisticsLevelled reports whether table has statistics of a time when it had less than
// half its rows (levelRowCounts).
func StatisticsLevelled(ctx context.Context, db *sql.DB, table string) (bool, error) {
	if DialectOf(db) == Postgres {
		return false, nil
	}
	tables, err := levelledTables(ctx, db)
	for _, t := range tables {
		if t == table {
			return true, err
		}
	}
	return false, err
}
