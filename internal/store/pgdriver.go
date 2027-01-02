package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// PostgresDriverName is the database/sql driver registered by this package:
// pgx's stdlib driver with `?` placeholders rebound to $n at execute time,
// so components keep one SQL text for both engines.
const PostgresDriverName = "ether-pgx"

func init() { sql.Register(PostgresDriverName, &pgDriver{}) }

var sharedRebind rebindCache

// pgDriver is the registered driver; Open takes a pgx connection string.
type pgDriver struct{}

func (d *pgDriver) Open(name string) (driver.Conn, error) {
	c, err := d.OpenConnector(name)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (d *pgDriver) OpenConnector(name string) (driver.Connector, error) {
	cfg, err := parsePostgresConfig(name)
	if err != nil {
		return nil, err
	}
	return newPGConnector(cfg, nil), nil
}

// pgConnector wraps pgx's connector. onClose, when set, runs once from
// sql.DB.Close (database/sql calls Close on connectors that implement
// io.Closer) — the test harness drops its throwaway schema there.
type pgConnector struct {
	inner   driver.Connector
	onClose func() error
	// domain names the database for request lineage (lineage.go).
	domain string
	name   string      // application_name
	places *pgPlaces   // nil: not counted
	few    atomic.Bool // see identify
	// silence is how long PostgreSQL hears nothing from a client of this pool until it takes
	// it for dead; 0 leaves that to PostgreSQL.
	silence time.Duration
	// watches: the watch of places is this connector's own and ends with it.
	watches  bool
	readMode *pgReadMode
}

func newPGConnector(cfg *pgx.ConnConfig, onClose func() error, opts ...stdlib.OptionOpenDB) *pgConnector {
	cfg = cfg.Copy()
	cfg.DialFunc = notePGCalls(cfg.DialFunc)
	domain := fmt.Sprintf("postgres:%s:%d/%s", cfg.Host, cfg.Port, cfg.Database)
	return &pgConnector{silence: postgresSilence, readMode: &pgReadMode{}, inner: stdlib.GetConnector(*cfg, opts...), onClose: onClose, domain: domain, name: cfg.RuntimeParams["application_name"]}
}

var _ io.Closer = (*pgConnector)(nil)

// limit keeps the connections that live in PostgreSQL to n (pgPlaces).
func (c *pgConnector) limit(n int, watch *pgWatch) *pgConnector {
	c.places = newPGPlaces(n, watch, c.name)
	c.readMode = watch.readMode
	return c
}

// open makes one attempt. way is the last call that a server, any of those it tries, took.
func (c *pgConnector) open(ctx context.Context) (_ *stdlib.Conn, way *pgNet, err error) {
	var taken atomic.Pointer[pgNet]
	conn, err := c.inner.Connect(context.WithValue(ctx, pgCallKey{}, &taken))
	if err != nil {
		return nil, taken.Load(), err
	}
	return conn.(*stdlib.Conn), taken.Load(), nil
}

func (c *pgConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.places == nil {
		conn, _, err := c.open(ctx)
		if err != nil {
			return nil, err
		}
		return &pgConn{inner: conn, domain: c.domain, readMode: c.readMode}, nil
	}
	place, err := c.places.take(ctx)
	if err != nil {
		return nil, err
	}
	conn, way, err := c.places.connect(ctx, c.open)
	if err != nil {
		place.failed(ctx, way != nil, err)
		return nil, err
	}
	place.net = way
	if place.proc, err = identify(ctx, conn.Conn(), c.silence, &c.few); err != nil {
		_ = place.closeConn(conn)
		return nil, err
	}
	return &pgConn{inner: conn, domain: c.domain, place: place, readMode: c.readMode}, nil
}

func (c *pgConnector) Driver() driver.Driver { return &pgDriver{} }

func (c *pgConnector) Close() error {
	if c.places != nil {
		c.places.close()
		if c.watches {
			c.places.watch.close()
		}
	}
	if c.onClose == nil {
		return nil
	}
	f := c.onClose
	c.onClose = nil
	return f()
}

// pgConn forwards to the pgx stdlib connection, rebinding every query.
type pgConn struct {
	inner  *stdlib.Conn
	domain string
	place  *pgPlace // nil: not counted

	readMode *pgReadMode
	serial   bool
}

var (
	_ driver.Conn               = (*pgConn)(nil)
	_ driver.ConnPrepareContext = (*pgConn)(nil)
	_ driver.ConnBeginTx        = (*pgConn)(nil)
	_ driver.ExecerContext      = (*pgConn)(nil)
	_ driver.QueryerContext     = (*pgConn)(nil)
	_ driver.Pinger             = (*pgConn)(nil)
	_ driver.SessionResetter    = (*pgConn)(nil)
	_ driver.NamedValueChecker  = (*pgConn)(nil)
)

// PgxConn exposes the underlying pgx connection (for use via sql.Conn.Raw).
func (c *pgConn) PgxConn() *pgx.Conn { return c.inner.Conn() }

func (c *pgConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *pgConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.inner.PrepareContext(ctx, sharedRebind.get(query))
	if err != nil {
		return nil, err
	}
	return pgStmt{stmt.(*stdlib.Stmt), query, c}, nil
}

type pgStmt struct {
	*stdlib.Stmt
	query string
	conn  *pgConn
}

func (s pgStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.conn.exec(ctx, s.query, args, func() (driver.Result, error) {
		return s.Stmt.ExecContext(ctx, args)
	})
}

func (s pgStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.conn.query(ctx, s.query, args, func() (driver.Rows, error) {
		return s.Stmt.QueryContext(ctx, args)
	})
}

func (c *pgConn) Close() error {
	if c.place != nil {
		return c.place.closeConn(c.inner)
	}
	return c.inner.Close()
}

func (c *pgConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *pgConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	rec := recorderFrom(ctx)
	signal := slowSignalsEnabled(ctx)
	if rec != nil || signal {
		start := time.Now()
		defer func() {
			d := time.Since(start)
			if rec != nil {
				rec.waited(d)
			}
			if signal {
				logSlowTxBegin(ctx, d)
			}
		}()
	}
	if err := c.applyReadMode(ctx); err != nil {
		return nil, err
	}
	tx, err := c.inner.BeginTx(ctx, opts)
	if err == nil && !opts.ReadOnly {
		if rec := withCensus(ctx, rec); rec != nil {
			rec.beganWrite()
		}
	} else if err == nil {
		censusBeganRead(ctx)
	}
	return tx, err
}

func (c *pgConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.exec(ctx, query, args, func() (driver.Result, error) {
		return c.inner.ExecContext(ctx, sharedRebind.get(query), args)
	})
	if err != nil {
		return nil, err
	}
	return pgResult{res}, nil
}

func measurePGExec(ctx context.Context, domain, query string, args []driver.NamedValue, exec func() (driver.Result, error)) (driver.Result, error) {
	rec := withCensus(ctx, statementRecorder(ctx, domain))
	signal := slowSignalsEnabled(ctx)
	if rec != nil || signal {
		site := statementSite(rec)
		noteStatementArgs(rec, query, site, args)
		start := time.Now()
		open := trackStatement(rec, query, site, start)
		defer func() {
			d := time.Since(start)
			if rec != nil {
				finishStatement(rec, open, query, site, 0, d)
				rec.addSQLCounts(statementCounts(query, true))
			}
			if signal {
				logSlowQuery(ctx, "exec", query, d)
			}
		}()
	}
	return exec()
}

func (c *pgConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.query(ctx, query, args, func() (driver.Rows, error) {
		return c.inner.QueryContext(ctx, sharedRebind.get(query), args)
	})
}

func measurePGQuery(ctx context.Context, domain, query string, args []driver.NamedValue, run func() (driver.Rows, error)) (driver.Rows, error) {
	rec := withCensus(ctx, statementRecorder(ctx, domain))
	signal := slowSignalsEnabled(ctx)
	if rec == nil && !signal {
		return run()
	}
	site := statementSite(rec)
	noteStatementArgs(rec, query, site, args)
	start := time.Now()
	open := trackStatement(rec, query, site, start)
	rows, err := run()
	d := time.Since(start)
	if signal {
		logSlowQuery(ctx, "query", query, d)
	}
	if rec == nil {
		return rows, err
	}
	rec.addSQLCounts(statementCounts(query, true))
	if err != nil {
		finishStatement(rec, open, query, site, 0, d)
		return nil, err
	}
	return countRows(rows, rec, query, site, d, open), nil
}

func (c *pgConn) Ping(ctx context.Context) error { return c.inner.Ping(ctx) }

func (c *pgConn) ResetSession(ctx context.Context) error {
	if err := c.inner.ResetSession(ctx); err != nil {
		return err
	}
	return c.applyReadMode(ctx)
}

// CheckNamedValue passes values straight to pgx, except bool and text. The
// schema stores flags in BIGINT columns (as SQLite stores them in INTEGER),
// so a Go bool binds as 0/1 the way it does on SQLite. Text loses what
// PostgreSQL cannot store (text_values.go).
func (c *pgConn) CheckNamedValue(nv *driver.NamedValue) error {
	if b, ok := nv.Value.(bool); ok {
		if b {
			nv.Value = int64(1)
		} else {
			nv.Value = int64(0)
		}
		return nil
	}
	guardPostgresArg(nv)
	return nil
}

// ErrNoLastInsertID is returned by Result.LastInsertId on PostgreSQL; use
// INSERT ... RETURNING instead.
var ErrNoLastInsertID = errors.New("store: LastInsertId is not supported on PostgreSQL; use RETURNING")

type pgResult struct{ driver.Result }

func (r pgResult) LastInsertId() (int64, error) { return 0, ErrNoLastInsertID }
