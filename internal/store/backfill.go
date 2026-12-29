package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Backfills of a migration that installs a derived structure.
//
// A migration that creates a table and fills it from the library in one
// statement holds the writer, before the server listens, for as long as the
// library is large. RegisterBackfill splits such a migration in two:
//
//   - The migration itself installs the schema (tables, indexes, the triggers
//     that keep the new structure current from then on) and nothing that
//     reads the library. Its script ends with BackfillPending(component),
//     which marks the backfill as owed.
//   - The backfill is a migration of a component of its own, applied in
//     chunks: before listening (offline) or after it (online upgrade, either
//     engine). A chunk replaces what it covers with what the library holds
//     now, so it is correct whatever the triggers wrote before it got there.
//
// A server that applied the migration in its older, inline form already has
// the structure filled and owes nothing: no mark was left for it, and the
// backfill is recorded on its first turn without reading anything.
//
// Readers of the structure ask Applied(ctx, db, component, 1) and, until it
// says yes, read what the previous release read. Nothing depends on a
// backfill component, so no other migration waits for it.

// backfillStart is the cursor a backfill's first chunk is called with when
// the migration that owes it was applied in this build's form.
const backfillStart = "pending"

const backfillPendingPrefix = createMigrationProgress + `;
INSERT INTO schema_migration_progress(component,version,cursor) VALUES('`

// BackfillPending is the statement that marks the backfill component as
// owed. Put it at the end of the script of the migration whose structure the
// backfill fills, for each engine.
func BackfillPending(component string) string {
	return backfillPendingPrefix + component + `',1,'` + backfillStart + `')
 ON CONFLICT(component,version) DO NOTHING;
`
}

// isBackfillMarker reports whether the entire script only marks a backfill
// as owed. Scripts with schema changes around the marker still need analysis.
func isBackfillMarker(script string) bool {
	tail, ok := strings.CutPrefix(script, backfillPendingPrefix)
	if !ok {
		return false
	}
	component, _, _ := strings.Cut(tail, "'")
	return script == BackfillPending(component)
}

// BackfillHold is the statement a PostgreSQL trigger function runs first
// when it keeps a structure a backfill replaces by totals, so that a chunk
// sees every write that adds to what it counts land wholly before or after
// it without holding the source table.
//
// While the backfill is owed (its mark row exists), the trigger takes the
// backfill's advisory lock shared, to the end of its transaction;
// HoldBackfill takes it exclusive. A chunk waits for the writes whose
// triggers ran before it, and writes whose triggers run after wait for the
// chunk and add to its totals. The lock lives in the lock manager, so many
// writers sharing it write nothing (no MultiXact), and a writer that holds
// it already takes it again without waiting. Once the backfill is done the
// mark is gone and the trigger takes nothing.
//
// A writer that has to wait for the lock says so in a notice, which the
// connection records during a census.
//
// A chunk holds nothing before it waits for the lock, and a writer that
// holds it shared never waits for the chunk, so the two cannot wait on each
// other through it; an online chunk also gives way rather than wait long
// (postgresChunkLimits).
func BackfillHold(component string) string {
	key := `hashtextextended('` + backfillHoldKey(component) + `',0)`
	return `IF EXISTS(SELECT 1 FROM schema_migration_progress WHERE component='` + component + `' AND version=1) THEN
 IF NOT pg_try_advisory_xact_lock_shared(` + key + `) THEN
  RAISE NOTICE USING ERRCODE = '` + backfillGateWaitCode + `', MESSAGE = 'Ether backfill gate wait', DETAIL = '` + component + `';
  PERFORM pg_advisory_xact_lock_shared(` + key + `);
 END IF;
END IF;
`
}

// backfillGateWaitCode is the SQLSTATE of the notice a trigger raises when
// it waits for a backfill's gate (BackfillHold): a chunk holds it, or waits
// for it ahead of the trigger.
const backfillGateWaitCode = "ET043"

// HoldBackfill takes the backfill component's advisory lock exclusive for
// the rest of tx (BackfillHold). A chunk calls it before it reads.
func HoldBackfill(ctx context.Context, tx *sql.Tx, component string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(?,0))`, backfillHoldKey(component))
	return err
}

func backfillHoldKey(component string) string { return "ether_backfill:" + component }

// BackfillChunk advances a backfill from cursor, "" at its start, by one
// bounded chunk in tx. It returns the cursor to continue from and whether
// the backfill is complete.
type BackfillChunk func(ctx context.Context, tx *sql.Tx, cursor string) (next string, done bool, err error)

// RegisterBackfill registers component/1 as the chunked backfill of the
// migration parent/version, for SQLite and PostgreSQL. Either function may
// be nil when the engine's migration fills the structure itself.
func RegisterBackfill(component, parent string, version int, sqlite, postgres BackfillChunk) {
	Register(component, 1, "")
	RegisterAfterVersion(component, 1, parent, version)
	wrap := func(chunk BackfillChunk) func(context.Context, *sql.Tx, string) (string, bool, error) {
		return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			switch {
			case chunk == nil, cursor == "":
				// Nothing is owed: the parent filled the structure inline,
				// or this engine's migration fills it itself.
				return cursor, true, nil
			case cursor == backfillStart:
				cursor = ""
			default:
				cursor = strings.TrimPrefix(cursor, "@")
			}
			next, done, err := chunk(ctx, tx, cursor)
			if err != nil || done {
				return next, done, err
			}
			if next == cursor {
				return "", false, fmt.Errorf("store: backfill %s did not advance its cursor %q", component, cursor)
			}
			// "" and "pending" mean something else to the wrapper.
			return "@" + next, false, nil
		}
	}
	RegisterSQLiteChunks(component, 1, wrap(sqlite))
	RegisterPostgresChunks(component, 1, wrap(postgres))
}

// KeyRange is the next range of a backfill that walks a table in the order
// of its key.
type KeyRange struct {
	// Where matches the range's rows; Args are its arguments.
	Where string
	Args  []any
	// Next is the cursor after the range; Last says the range runs to the
	// end of the table.
	Next string
	Last bool
}

// NextKeyRange reads the range of table that follows cursor ("" at the
// start) and holds at most ChunkRows(ctx, ceiling) rows, in the order of the
// key columns order ("source_id,key"). Where names the columns with alias.
// order must be the table's primary key, or another unique key with an
// index, so that the range is found without reading what precedes it.
func NextKeyRange(ctx context.Context, tx *sql.Tx, table, alias, order, cursor string, ceiling int) (KeyRange, error) {
	named, err := KeyOrder(ctx, tx, table, strings.Split(order, ",")...)
	if err != nil {
		return KeyRange{}, err
	}
	return nextKeyRange(ctx, tx, table, named, alias, order, cursor, ceiling)
}

func nextKeyRange(ctx context.Context, tx *sql.Tx, table, named, alias, order, cursor string, ceiling int) (KeyRange, error) {
	columns := strings.Split(order, ",")
	qualified := make([]string, len(columns))
	for i, column := range columns {
		qualified[i] = column
		if alias != "" {
			qualified[i] = alias + "." + column
		}
	}
	tuple := func(names []string) string { return "(" + strings.Join(names, ",") + ")" }
	marks := "(" + strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",") + ")"
	var low []any
	if cursor != "" {
		decoder := json.NewDecoder(strings.NewReader(cursor))
		decoder.UseNumber()
		if err := decoder.Decode(&low); err != nil || len(low) != len(columns) {
			return KeyRange{}, fmt.Errorf("store: bad backfill cursor %q for %s", cursor, table)
		}
		for i, v := range low {
			if n, ok := v.(json.Number); ok {
				if whole, err := n.Int64(); err == nil {
					low[i] = whole
				} else if real, err := n.Float64(); err == nil {
					low[i] = real
				}
			}
		}
	}
	var r KeyRange
	after := "1=1"
	if low != nil {
		after = tuple(columns) + ">" + marks
	}
	high := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range high {
		targets[i] = &high[i]
	}
	pinned := ByRowid(ctx) != "" && strings.HasPrefix(table, "(") // its caller names the order inside
	err := tx.QueryRowContext(ctx, "SELECT "+order+" FROM "+table+named+" WHERE "+after+" ORDER BY "+order+" LIMIT 1 OFFSET ?",
		append(append([]any(nil), low...), ChunkRows(ctx, ceiling)-1)...).Scan(targets...)
	r.Last = errors.Is(err, sql.ErrNoRows)
	if err != nil && !r.Last {
		return KeyRange{}, err
	}
	within := ""
	if low != nil {
		within, r.Args = after, low
	}
	if !r.Last {
		for i, v := range high {
			if b, ok := v.([]byte); ok {
				high[i] = string(b)
			}
		}
		if within != "" {
			within += " AND "
		}
		within += tuple(columns) + "<=" + marks
		r.Args = append(append([]any(nil), r.Args...), high...)
	}
	switch {
	case within == "":
		r.Where = "1=1"
	case pinned || named != "":
		// SQLite reckons a list of keys as a few rows whatever its statistics say, and
		// goes by it in any statement that has it. Of a range between two keys it takes
		// a sixty-fourth of the table, and an old index can look cheaper.
		r.Where = tuple(qualified) + " IN (SELECT " + order + " FROM " + table + named + " WHERE " + within + ")"
	default:
		r.Where = strings.ReplaceAll(within, tuple(columns), tuple(qualified))
	}
	if r.Last {
		return r, nil
	}
	next, err := json.Marshal(high)
	r.Next = string(next)
	return r, err
}

// ByKey hands bite the rows of table after cursor, one at a time in the order of its key
// (see NextKeyRange), until the turn has taken as long as one should (chunkTarget), or has
// ChunkRows(ctx, ceiling) rows. It is for rows that lie scattered over large indexes: on a
// disk that others keep busy one such row can take a second, and no number of rows says
// beforehand how long the writer is held.
func ByKey(ctx context.Context, tx *sql.Tx, table, order, cursor string, ceiling int, bite func(KeyRange) error) (next string, last bool, err error) {
	named, err := KeyOrder(ctx, tx, table, strings.Split(order, ",")...)
	if err != nil {
		return "", false, err
	}
	most, began := ChunkRows(ctx, ceiling), time.Now()
	for taken := 1; ; taken++ {
		r, err := nextKeyRange(ctx, tx, table, named, "", order, cursor, 1)
		if err != nil {
			return "", false, err
		}
		// SQLite compiles a statement again each time a bound end of a range changes, to
		// plan by its value. For one row that took as long as the row itself. "+?" has no value
		// to plan by.
		r.Where = strings.ReplaceAll(r.Where, "?", "+?")
		if err := bite(r); err != nil {
			return "", false, err
		}
		if cursor = r.Next; r.Last || taken >= most || time.Since(began) >= chunkTarget {
			return cursor, r.Last, nil
		}
	}
}

type sqliteChunkKey struct{}

// ByRowid is what a chunk of a SQLite migration puts after a table it reads in the order
// of its INTEGER PRIMARY KEY, and "" on PostgreSQL. SQLite chooses by its statistics, and
// those of an upgrade are of an earlier day: it has read and sorted a whole index of 3.9
// million titles for each next eight of them.
func ByRowid(ctx context.Context) string {
	if on, _ := ctx.Value(sqliteChunkKey{}).(bool); on {
		return " NOT INDEXED"
	}
	return ""
}

// KeyOrder is ByRowid for a table whose key may be another one: it names the index that
// has the columns in their order. It is "" for a query in place of a table, whose caller
// says it inside, and where there is no such index.
func KeyOrder(ctx context.Context, tx *sql.Tx, table string, columns ...string) (string, error) {
	byRowid := ByRowid(ctx)
	if byRowid == "" || strings.HasPrefix(table, "(") {
		return "", nil
	}
	if len(columns) == 1 {
		var rowid bool
		if err := tx.QueryRowContext(ctx, `SELECT ?='rowid' OR (SELECT COUNT(*)=1 AND MAX(name=? AND UPPER(type)='INTEGER') FROM pragma_table_info(?) WHERE pk>0)
 AND EXISTS(SELECT 1 FROM pragma_table_list(?) WHERE wr=0)`, columns[0], columns[0], table, table).Scan(&rowid); err != nil || rowid {
			return byRowid, err
		}
	}
	var index string
	err := tx.QueryRowContext(ctx, `SELECT i.name FROM pragma_index_list(?) i WHERE i."unique"=1 AND i.partial=0
 AND (SELECT group_concat(name) FROM (SELECT name FROM pragma_index_info(i.name) ORDER BY seqno))=? LIMIT 1`, table, strings.Join(columns, ",")).Scan(&index)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return " INDEXED BY " + quoteIdent(index), err
}

// WhenApplied calls done once component/version is recorded on db, looking
// again with a growing pause until ctx ends. A service that keeps what a
// backfill changes in memory reloads it this way when the backfill
// finishes after the server listens.
func WhenApplied(ctx context.Context, db *sql.DB, component string, version int, done func(context.Context)) {
	if ready, err := Applied(ctx, db, component, version); err == nil && ready {
		return
	}
	go func() {
		wait := time.Second
		for {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if ready, err := Applied(ctx, db, component, version); err == nil && ready {
				done(ctx)
				return
			}
			wait = min(wait*2, 30*time.Second)
		}
	}()
}

// RegisterRangeBackfill registers a backfill that walks table in the order
// of its key columns order and runs statements over each range of at most
// ChunkRows(ceiling) rows. Each "$range" in a statement becomes the range's
// condition, naming the columns with the table's own name, and takes the
// range's arguments; the statements may use no other arguments. postgres
// nil runs the SQLite statements on PostgreSQL too.
func RegisterRangeBackfill(component, parent string, version int, table, order string, ceiling int, sqlite, postgres []string) {
	chunk := func(statements []string) BackfillChunk {
		return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			r, err := NextKeyRange(ctx, tx, table, table, order, cursor, ceiling)
			if err != nil {
				return "", false, err
			}
			for _, statement := range statements {
				var args []any
				for range strings.Count(statement, "$range") {
					args = append(args, r.Args...)
				}
				if _, err := tx.ExecContext(ctx, strings.ReplaceAll(statement, "$range", "("+r.Where+")"), args...); err != nil {
					return "", false, err
				}
			}
			return r.Next, r.Last, nil
		}
	}
	if postgres == nil {
		postgres = sqlite
	}
	RegisterBackfill(component, parent, version, chunk(sqlite), chunk(postgres))
}
