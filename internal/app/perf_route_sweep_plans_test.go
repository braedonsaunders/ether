package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5"
)

// Each scale has its own planning clone and shares estimates across workers.
// Inspection uses that clone's original table sizes and planner statistics.
type routeSweepPlans struct {
	mu   sync.Mutex
	db   *sql.DB
	work map[string]routeSweepPlanResult
	rows map[string]int64
}

type routeSweepPlanResult struct {
	work perfharness.SweepWork
	err  error
}

func newRouteSweepPlans(db *sql.DB) *routeSweepPlans {
	return &routeSweepPlans{
		db:   db,
		work: make(map[string]routeSweepPlanResult),
		rows: make(map[string]int64),
	}
}

var sweepPlanSQL = regexp.MustCompile(`(?is)^\s*(?:(?:--[^\n]*\n|/\*.*?\*/)\s*)*(SELECT|WITH|TABLE|VALUES|UPDATE|DELETE|INSERT|REPLACE|MERGE)\b`)

// An unfiltered, unordered single-table window with no offset can stop as
// soon as it produces its result. A LIMIT over filters, joins or a sort may
// still have to look at the whole table.
var sweepSimpleLimit = regexp.MustCompile(`(?i)^\s*SELECT\s+[\w.*,\s]+\s+FROM\s+\w+\s+LIMIT\s+(?:\?\d*|\$\d+|\d+)\s*;?\s*$`)

func (p *routeSweepPlans) measure(ctx context.Context, statements []store.StatementStat) (perfharness.SweepWork, error) {
	dialect := store.DialectOf(p.db)
	var total perfharness.SweepWork
	fingerprints := make([]string, len(statements))
	if len(statements) != 0 {
		total.Statements = make(map[string]perfharness.SweepStatementWork)
	}
	for i, statement := range statements {
		fingerprint, write := store.FingerprintStatement(statement.SQL, dialect)
		fingerprints[i] = fingerprint
		entry := total.Statements[fingerprint]
		entry.Count += statement.Count
		entry.Write = entry.Write || write
		total.Statements[fingerprint] = entry
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	db := p.db
	for i, statement := range statements {
		query := statement.SQL
		if !sweepPlanSQL.MatchString(query) {
			continue
		}
		if statement.Open != 0 {
			return total, fmt.Errorf("scan work unavailable: a database statement is still open")
		}
		result, cached := p.work[query]
		if !cached {
			if dialect == store.Postgres {
				result.work, result.err = p.postgres(ctx, db, query)
			} else {
				result.work, result.err = p.sqlite(ctx, db, query)
			}
			p.work[query] = result
		}
		if result.err != nil {
			// Driver errors can include SQL literals. Keep the report
			// limited to the operation and the error category.
			id := sha256.Sum256([]byte(query))
			var coded interface{ SQLState() string }
			if errors.As(result.err, &coded) {
				return total, fmt.Errorf("scan plan unavailable on %s for statement %x (SQLSTATE %s)", store.DialectOf(db), id[:6], coded.SQLState())
			}
			return total, fmt.Errorf("scan plan unavailable on %s for statement %x (%T)", store.DialectOf(db), id[:6], result.err)
		}
		work := result.work
		scanRows := work.ScanRows * statement.Count
		if sweepSimpleLimit.MatchString(query) {
			scanRows = min(scanRows, statement.Rows)
		}
		total.ScanRows += scanRows
		sortRows := work.SortRows * statement.Count
		total.SortRows += sortRows
		entry := total.Statements[fingerprints[i]]
		entry.ScanRows += scanRows
		entry.SortRows += sortRows
		total.Statements[fingerprints[i]] = entry
	}
	return total, nil
}

func sweepQuoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (p *routeSweepPlans) countTable(ctx context.Context, db *sql.DB, qualified string) (int64, error) {
	if n, ok := p.rows[qualified]; ok {
		return n, nil
	}
	var n int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+qualified).Scan(&n); err != nil {
		return 0, err
	}
	p.rows[qualified] = n
	return n, nil
}

type sweepSQLiteLoop struct {
	parent int
	name   string
	scan   bool
	// A full index walk is relevant when it feeds a temporary sort.
	indexed     bool
	rangeLookup bool
}

var sweepSQLiteFrom = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+`)
var sweepSQLiteSource = regexp.MustCompile(`(?i)^(?:main\.)?(\w+)(?:\s+(?:AS\s+)?(\w+))?`)

// The pinned modernc driver exposes DBStatus but has no statement status API.
// EQP supplies the loop shape, and counts from the fixture give a full scan's
// size. Temporary B-trees fed by whole scans or index ranges use the input
// table size as a conservative estimate. A sort over point lookups alone
// contributes no estimated unbounded work.
func (p *routeSweepPlans) sqlite(ctx context.Context, db *sql.DB, query string) (perfharness.SweepWork, error) {
	_, params := store.Rebind(query)
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, make([]any, params)...)
	if err != nil {
		return perfharness.SweepWork{}, err
	}
	defer rows.Close()
	var loops []sweepSQLiteLoop
	sorts := make(map[int]int64)
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return perfharness.SweepWork{}, err
		}
		if strings.HasPrefix(detail, "USE TEMP B-TREE") {
			sorts[parent]++
			continue
		}
		kind, rest, _ := strings.Cut(detail, " ")
		name, access, _ := strings.Cut(rest, " ")
		if (kind != "SCAN" && kind != "SEARCH") || name == "" || strings.Contains(access, "VIRTUAL TABLE INDEX") {
			continue
		}
		loops = append(loops, sweepSQLiteLoop{
			parent: parent, name: name, scan: kind == "SCAN",
			indexed: strings.Contains(access, " INDEX "), rangeLookup: strings.ContainsAny(access, "<>"),
		})
	}
	if err := rows.Err(); err != nil {
		return perfharness.SweepWork{}, err
	}
	if err := rows.Close(); err != nil {
		return perfharness.SweepWork{}, err
	}
	aliases := make(map[string]string)
	for _, from := range sweepSQLiteFrom.FindAllStringIndex(query, -1) {
		if match := sweepSQLiteSource.FindStringSubmatch(query[from[1]:]); match != nil && match[2] != "" {
			aliases[strings.ToLower(match[2])] = match[1]
		}
	}
	var work perfharness.SweepWork
	for _, loop := range loops {
		scan := loop.scan && !loop.indexed
		sortCount := sorts[loop.parent]
		if !scan && (sortCount == 0 || !loop.scan && !loop.rangeLookup) {
			continue
		}
		table := loop.name
		// EQP uses aliases for base tables and also reports scans of CTEs and
		// transient results. Only size physical tables in the fixture.
		if alias := aliases[strings.ToLower(table)]; alias != "" {
			table = alias
		}
		var physical string
		err := db.QueryRowContext(ctx, `SELECT name FROM main.sqlite_schema WHERE type='table' AND name=? COLLATE NOCASE`, table).Scan(&physical)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return work, err
		}
		n, err := p.countTable(ctx, db, `main.`+sweepQuoteIdentifier(physical))
		if err != nil {
			return work, err
		}
		if scan {
			work.ScanRows += n
		}
		work.SortRows += n * sortCount
	}
	return work, nil
}

type sweepPostgresNode struct {
	Type     string              `json:"Node Type"`
	Schema   string              `json:"Schema"`
	Relation string              `json:"Relation Name"`
	Rows     int64               `json:"Plan Rows"`
	Children []sweepPostgresNode `json:"Plans"`
}

// PostgreSQL 14 does not have EXPLAIN (GENERIC_PLAN). Force a generic plan
// for a prepared statement instead, using the same approach as the hot-plan
// gate. EXPLAIN without ANALYZE works without pg_stat_statements, and does
// not execute the captured statement even when it is a write.
func (p *routeSweepPlans) postgres(ctx context.Context, db *sql.DB, query string) (perfharness.SweepWork, error) {
	plan, err := sweepPostgresPlan(ctx, db, query)
	if err != nil {
		return perfharness.SweepWork{}, err
	}
	n, err := p.postgresScanRows(ctx, db, plan)
	return perfharness.SweepWork{ScanRows: n}, err
}

func sweepPostgresPlan(ctx context.Context, db *sql.DB, query string) (sweepPostgresNode, error) {
	bound, _ := store.Rebind(query)
	conn, err := db.Conn(ctx)
	if err != nil {
		return sweepPostgresNode{}, err
	}
	defer conn.Close()

	var encoded []byte
	err = conn.Raw(func(driverConn any) error {
		pg := driverConn.(interface{ PgxConn() *pgx.Conn }).PgxConn()
		tx, err := pg.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_generic_plan"); err != nil {
			return err
		}

		// The extended protocol parses exactly one statement and describes
		// its parameters, including queries already using native placeholders.
		const name = "ether_route_sweep_plan"
		stmt, err := tx.Prepare(ctx, name, bound)
		if err != nil {
			return err
		}
		defer func() {
			// A failed EXPLAIN aborts the transaction, but the prepared
			// statement persists on the connection.
			_ = tx.Rollback(ctx)
			_ = pg.Deallocate(ctx, name)
		}()

		explain := "EXPLAIN (FORMAT JSON, VERBOSE) EXECUTE " + name
		if n := len(stmt.ParamOIDs); n != 0 {
			explain += "(" + strings.Repeat("NULL,", n-1) + "NULL)"
		}
		return tx.QueryRow(ctx, explain, pgx.QueryExecModeSimpleProtocol).Scan(&encoded)
	})
	if err != nil {
		return sweepPostgresNode{}, err
	}
	var plans []struct{ Plan sweepPostgresNode }
	if err := json.Unmarshal(encoded, &plans); err != nil {
		return sweepPostgresNode{}, err
	}
	if len(plans) != 1 || plans[0].Plan.Type == "" {
		return sweepPostgresNode{}, fmt.Errorf("unexpected PostgreSQL plan")
	}
	return plans[0].Plan, nil
}

func (p *routeSweepPlans) postgresScanRows(ctx context.Context, db *sql.DB, plan sweepPostgresNode) (int64, error) {
	var total int64
	if plan.Type == "Seq Scan" {
		total = plan.Rows
		if plan.Schema != "" && plan.Relation != "" {
			// Plan Rows is after filtering and can also be stale. Size
			// the underlying relation to catch scans masked by either.
			n, err := p.countTable(ctx, db, sweepQuoteIdentifier(plan.Schema)+"."+sweepQuoteIdentifier(plan.Relation))
			if err != nil {
				return 0, err
			}
			total = max(total, n)
		}
	}
	for _, child := range plan.Children {
		n, err := p.postgresScanRows(ctx, db, child)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}
