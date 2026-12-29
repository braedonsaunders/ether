package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Changing the schema beside viewers.
//
// After a commit that changed the schema, every SQLite connection reads the
// whole schema again at its next statement, about 80 ms for the 2,000 indexes
// an upgrade can meet. Sixteen of them do it at once and wait for each other
// at the driver's one allocator: 1.3 seconds for each and more, for one commit
// (schema_line.go has them read in turn). An
// upgrade that built and dropped its indexes one by one made 700 such commits,
// and Homes took 15 seconds and more.
//
// What counts is the commits, not what they hold. So a turn that changes the
// schema takes as much as holds the writer for about schemaGroupHold, and a
// server's queue rests for schemaGroupGap after it (ServeOnlineWork).
const (
	schemaGroupHold = time.Second
	schemaGroupGap  = 2 * time.Second
	// schemaReadAhead is how long a turn that drops reads for, holding nothing.
	// What it has not read cannot be in its commit.
	schemaReadAhead = 10 * time.Second
)

// awaitSchemaGap waits until connections have had time to read the last change
// that background work made.
func (g *writeGate) awaitSchemaGap(ctx context.Context) {
	if g == nil {
		return
	}
	if wait := schemaGroupGap - time.Since(time.Unix(0, g.schemaChanged.Load())); wait > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// watchSchema notes whether what follows in tx changes the schema: changed
// is called before the commit and committed after it.
func (g *writeGate) watchSchema(ctx context.Context, tx *sql.Tx) (changed func() error, committed func()) {
	var before, after int64
	if g == nil {
		return func() error { return nil }, func() {}
	}
	err := tx.QueryRowContext(ctx, `PRAGMA main.schema_version`).Scan(&before)
	return func() error {
			if err == nil {
				err = tx.QueryRowContext(ctx, `PRAGMA main.schema_version`).Scan(&after)
			}
			return err
		}, func() {
			if after != before {
				g.schemaChanged.Store(time.Now().UnixNano())
				g.schemaCommits.Add(1)
				g.kickSchema()
			}
		}
}

// SchemaCommits is how many commits of background work changed db's schema
// since it was opened.
func SchemaCommits(ctx context.Context, db *sql.DB) int64 {
	if g := gateOfDB(ctx, db); g != nil {
		return g.schemaCommits.Load()
	}
	return 0
}

// droppedObject is a b-tree to drop: an index, or a table without any.
type droppedObject struct{ table, index string }

func (o droppedObject) statement() string {
	if o.index != "" {
		return `DROP INDEX IF EXISTS main.` + quoteIdent(o.index)
	}
	return `DROP TABLE IF EXISTS main.` + quoteIdent(o.table)
}

// droppedObjects lists tables' indexes and then the tables, in order.
func droppedObjects(ctx context.Context, q queryer, tables ...string) ([]droppedObject, error) {
	var out []droppedObject
	for _, table := range tables {
		exists, err := sqliteTableExists(ctx, q, table)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		indexes, err := ownIndexes(ctx, q, table)
		if err != nil {
			return nil, err
		}
		for _, index := range indexes {
			out = append(out, droppedObject{table: table, index: index.name})
		}
		out = append(out, droppedObject{table: table})
	}
	return out, nil
}

// keyIndexes lists the indexes SQLite made for table's own constraints. They
// have no statement, and cannot be dropped alone.
func keyIndexes(ctx context.Context, q queryer, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='index' AND tbl_name=? AND sql IS NULL AND rootpage<>0 ORDER BY rowid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// DropSQLiteTablesTurn takes a turn toward taking tables out that nobody uses any more
// (retireBatch) and reports whether none is left. With ErrOnlinePutOff the turn did nothing,
// and is to be taken again later. A start must not wait for that: see RetireSQLiteTables.
func DropSQLiteTablesTurn(ctx context.Context, db *sql.DB, tables ...string) (bool, error) {
	for _, table := range tables {
		exists, err := sqliteTableExists(ctx, db, table)
		if err != nil {
			return false, err
		}
		if !exists {
			continue
		}
		// They would run for each row, and a drop runs none.
		var trigger string
		err = db.QueryRowContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='trigger' AND tbl_name=? COLLATE NOCASE LIMIT 1`, table).Scan(&trigger)
		if err == nil {
			_, err = runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
				_, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS main.`+quoteIdent(trigger))
				return true, err
			})
			return false, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if g := gateOfDB(ctx, db); g != nil && ctx.Value(chunkPaceKey{}) == nil {
			ctx = withChunkPace(ctx, g.swapPace(table))
		}
		if _, err := retireBatch(ctx, db, table); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

// DropSQLiteTables takes tables out in the caller's transaction and reports whether it is
// done. In a chunk of an online upgrade they only get the name of a retired table, which
// takes a moment, and go afterwards in turns of their own (resumeSwaps). Elsewhere nobody
// waits, and they are dropped.
func DropSQLiteTables(ctx context.Context, tx *sql.Tx, tables ...string) (bool, error) {
	online := ctx.Value(chunkPaceKey{}) != nil
	restore := func() error { return nil }
	if online {
		var err error
		if restore, err = legacyAlterTable(ctx, tx); err != nil {
			return false, err
		}
	}
	err := func() error {
		for _, table := range tables {
			if exists, err := sqliteTableExists(ctx, tx, table); err != nil {
				return err
			} else if !exists {
				continue
			}
			if online {
				if left, err := sqliteTableExists(ctx, tx, newTableSwap(table).retired); err != nil {
					return err
				} else if left {
					return errOnlinePutOff // of the last time
				}
				if err := retireSQLiteTable(ctx, tx, table); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `DROP TABLE main.`+quoteIdent(table)); err != nil {
				return err
			}
		}
		return nil
	}()
	if rerr := restore(); err == nil {
		err = rerr
	}
	return err == nil, err
}

// groupTurn runs, in one commit, what the index-only steps can do in one turn:
// drops, and the indexes whose build is known to be short, of whatever step.
// Each step finds its own done and records itself. It reports whether it ran
// anything. The first index of a large table is built alone and measured
// (noteIndexHold).
func (p *onlineUpgrade) groupTurn(ctx context.Context, db *sql.DB) (bool, error) {
	p.mu.Lock()
	if p.ungrouped {
		p.mu.Unlock()
		return false, nil
	}
	var steps []*onlineStep
	for _, s := range p.steps {
		if s.kind != onlineIndexes || s.finished || s.failed {
			continue
		}
		// What an index needs besides other indexes is there.
		early := true
		for _, need := range s.needs {
			early = early && (need.finished || need.kind == onlineIndexes && !need.failed)
		}
		if early {
			steps = append(steps, s)
		}
	}
	p.mu.Unlock()
	// The first steps of an upgrade that rests take none of the others along.
	work := onlineWorkOf(db)
	steps = slices.DeleteFunc(steps, func(s *onlineStep) bool { return work.rests(stepWorkKey(s)) })
	if len(steps) == 0 {
		return false, nil
	}
	var builds []onlineIndexOp
	var drops []droppedObject
	seen := map[string]bool{}
	sizes := map[string]int64{}
	left := schemaGroupHold
	for _, s := range steps {
		done, err := s.opsDone(ctx, db)
		if err != nil {
			return p.ungroup(ctx, err)
		}
		p.mu.Lock()
		runnable := s.runnable()
		p.mu.Unlock()
		built := true
		for i, op := range s.ops {
			if done[i] || op.drop {
				continue
			}
			built = false
			name := strings.ToLower(op.name)
			if seen[name] {
				continue
			}
			hold, known, err := p.gate.predictIndexHold(ctx, db, op.table, sizes)
			if err != nil {
				return p.ungroup(ctx, err)
			}
			if known && hold <= left {
				seen[name] = true
				left -= hold
				builds = append(builds, op)
			}
		}
		for i, op := range s.ops {
			if !done[i] && op.drop && built && runnable {
				var table string
				err := db.QueryRowContext(ctx, `SELECT tbl_name FROM main.sqlite_schema WHERE type='index' AND name=? COLLATE NOCASE`, op.name).Scan(&table)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return false, err
				}
				drops = append(drops, droppedObject{table: table, index: op.name})
			}
		}
	}
	if len(builds) > 1 {
		return p.buildGroup(ctx, db, builds, sizes)
	}
	if len(drops) == 0 {
		return false, nil
	}
	n, more, err := dropTurn(ctx, db, drops)
	return n != 0 || more, err
}

// ungroup ends the grouping: one of the steps cannot be done, and some may have
// to wait for it. They go on one at a time, and its own turn reports it.
func (p *onlineUpgrade) ungroup(ctx context.Context, err error) (bool, error) {
	if ctx.Err() != nil || writeInterrupted(err) {
		return false, err
	}
	p.mu.Lock()
	p.ungrouped = true
	p.mu.Unlock()
	return false, nil
}

// predictIndexHold is how long building an index of table holds the writer.
// known is false for a large table that this process has built none on, or that
// is given its indexes by a swap.
func (g *writeGate) predictIndexHold(ctx context.Context, db *sql.DB, table string, sizes map[string]int64) (hold time.Duration, known bool, err error) {
	rows, ok := sizes[table]
	if !ok {
		if exists, err := sqliteTableExists(ctx, db, table); err != nil || !exists {
			return 0, false, errors.Join(err, fmt.Errorf("table %s is not there", table))
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM `+quoteIdent(table)+` LIMIT ?)`, analyzeCopyRows+1).Scan(&rows); err != nil {
			return 0, false, fmt.Errorf("count %s: %w", table, err)
		}
		if rows > analyzeCopyRows {
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(table)).Scan(&rows); err != nil {
				return 0, false, fmt.Errorf("count %s: %w", table, err)
			}
		}
		sizes[table] = rows
	}
	if g == nil || g.swaps.everyTable.Load() && rows > 0 {
		return 0, false, nil
	}
	if copying, err := sqliteTableExists(ctx, db, newTableSwap(table).swap); err != nil || copying {
		return 0, false, err
	}
	if rows <= analyzeCopyRows {
		return time.Duration(rows) * 5 * time.Microsecond, true, nil
	}
	g.swaps.mu.Lock()
	defer g.swaps.mu.Unlock()
	hold = time.Duration(g.swaps.holds[table] * float64(rows))
	return hold, hold != 0, nil
}

func (p *onlineUpgrade) buildGroup(ctx context.Context, db *sql.DB, builds []onlineIndexOp, sizes map[string]int64) (bool, error) {
	for _, op := range builds {
		if sizes[op.table] > analyzeCopyRows {
			if _, err := preReadIndexTable(ctx, db, op.table, op.shape); err != nil {
				return false, fmt.Errorf("read %s before building %s: %w", op.table, op.name, err)
			}
		}
	}
	if err := p.gate.awaitSaves(ctx); err != nil {
		return false, err
	}
	var names []string
	var held time.Duration
	_, err := runOnlineStep(withSQLiteIndexBuild(withSQLiteIdleWriter(ctx)), db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		began := time.Now()
		defer func() { held = time.Since(began) }()
		p.gate.extendHeld(time.Now().Add(maintenanceHold))
		for _, op := range builds {
			if len(names) > 0 && time.Since(began) > 2*schemaGroupHold {
				break
			}
			if exists, err := sqliteIndexExists(ctx, tx, op.name); err != nil {
				return false, err
			} else if exists {
				continue
			}
			holdCensusIndexBuild(ctx, op.name)
			if err := createIndexAnalyzedTx(ctx, tx, op.table, SQLiteIndex{Name: op.name, DDL: op.sql}, nil); err != nil {
				return false, err
			}
			names = append(names, op.name)
		}
		return true, nil
	})
	if err != nil {
		return p.ungroup(ctx, fmt.Errorf("build %d indexes: %w", len(builds), err))
	}
	if len(names) == 0 {
		return false, nil
	}
	p.gate.indexBuilds.built.Add(int64(len(names)))
	storeLog().Info("store: built indexes together", "count", len(names), "indexes", strings.Join(names, " "), "held", held.Round(time.Millisecond))
	return true, nil
}
