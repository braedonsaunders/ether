package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

var sqliteCachedDriver *stmtDriver

func init() {
	configureSQLiteRuntime()
	probe, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		panic(err)
	}
	inner := probe.Driver()
	_ = probe.Close()
	sqliteCachedDriver = &stmtDriver{inner: inner}
	sql.Register("sqlite-cached", sqliteCachedDriver)
}

// stmtDriver hides the SQLite connection's Queryer and Execer so database/sql
// prepares each statement. Prepared statements are cached per connection, so a
// page does not re-parse SQL it already ran on that connection.
type stmtDriver struct{ inner driver.Driver }

func (d *stmtDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.open(name)
	if err != nil {
		return nil, err
	}
	// A new connection may be used before its first ResetSession.
	conn.sessionReady = runSQLiteSessionSetups(context.Background(), conn.inner)
	return conn, nil
}

func (d *stmtDriver) open(name string) (*stmtConn, error) {
	gate := gateFor(name)
	inner, err := d.inner.Open(name)
	if err != nil {
		return nil, gate.observeIO(err)
	}
	return &stmtConn{inner: inner, free: map[string][]driver.Stmt{}, gate: gate}, nil
}

const stmtPoolCap = 4

// A reservation bounds the entire connection's SQLite statement memory,
// including in-use statements, plus the cache's SQL keys and bookkeeping.
// Fixed reservations avoid closing statements on another connection while it
// is in use and impose a process-wide bound without serializing readers.
const stmtCacheConnections = 16
const stmtCacheBytes = 2 << 20
const stmtCacheEntries = 128

type stmtCacheQuota struct {
	sync.Mutex
	count int
}

var stmtReservations, readerStmtReservations stmtCacheQuota

type stmtRank struct {
	hits uint32
	used uint64
}

type stmtConn struct {
	inner            driver.Conn
	mu               sync.Mutex
	free             map[string][]driver.Stmt
	rank             map[string]stmtRank
	clock            uint64
	reserved         bool
	readOnlyPool     bool
	freeEntries      int
	freeOverhead     int
	backgroundRetire bool
	discarded        atomic.Bool
	// gate admits one writer at a time among this process's connections to
	// the database; inTx is set while this connection's write transaction
	// holds it. database/sql uses a connection from one goroutine at a time.
	gate *writeGate
	inTx bool
	// sessionReady records that the registered SQLite session setups
	// have installed their connection-local state on inner.
	sessionReady bool
}

func (c *stmtConn) endTx() {
	if c.inTx {
		c.inTx = false
		c.gate.release()
	}
}

// admitWrite takes the gate for one statement outside a transaction. The
// returned release must be called when the statement is done.
func (c *stmtConn) admitWrite(ctx context.Context, kind statementKind) (func(), error) {
	if c.gate == nil || c.inTx || kind&sqliteWriter == 0 || ctx.Value(checkpointFenceKey{}) == c.gate {
		return func() {}, nil
	}
	if err := c.gate.acquire(ctx); err != nil {
		return nil, err
	}
	return c.gate.release, nil
}

func (c *stmtConn) Prepare(query string) (driver.Stmt, error) {
	return c.prepare(context.Background(), query)
}

func (c *stmtConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return c.prepare(ctx, query)
}

func (c *stmtConn) prepare(ctx context.Context, query string) (driver.Stmt, error) {
	c.mu.Lock()
	if n := len(c.free[query]); n > 0 {
		stmt := c.free[query][n-1]
		c.free[query] = c.free[query][:n-1]
		c.freeEntries--
		c.freeOverhead -= 2*len(query) + 512
		c.clock++
		r := c.rank[query]
		if r.hits < 255 {
			r.hits++
		}
		r.used = c.clock
		c.rank[query] = r
		c.mu.Unlock()
		return stmtHold{owner: c, query: query, inner: stmt, reused: true}, nil
	}
	c.mu.Unlock()
	// Prepare off the cache lock so one in-flight query cannot block another
	// connection from taking a statement.
	if finish := trackQueryWait(ctx, statementPrepare); finish != nil {
		defer finish()
	}
	if slowSignalsEnabled(ctx) {
		start := time.Now()
		defer func() { logSlowQuery(ctx, "prepare", query, time.Since(start)) }()
	}
	prepare := func(text string) (driver.Stmt, error) {
		if p, ok := c.inner.(driver.ConnPrepareContext); ok {
			return p.PrepareContext(ctx, text)
		}
		return c.inner.Prepare(text)
	}
	prepared, err := prepare(query)
	// An online upgrade builds some indexes after the server listens. A
	// statement pinned to one of them runs without the pin until it exists.
	// The unpinned statement is not cached, so the pin returns with the index.
	text := query
	for attempt := 0; err != nil && attempt < 8; attempt++ {
		unpinned, ok := c.gate.withoutPendingHint(text, err)
		if !ok {
			break
		}
		text = unpinned
		if prepared, err = prepare(text); err == nil {
			return stmtHold{owner: c, query: query, inner: prepared, transient: true}, nil
		}
	}
	if err != nil {
		return nil, c.observeIO(err)
	}
	return stmtHold{owner: c, query: query, inner: prepared}, nil
}

// Each hit buys a bounded amount of recency. A hot statement survives a
// stream of one-offs, but a previously hot statement becomes a victim when
// it has gone unused for long enough.
func (r stmtRank) evictionPriority() uint64 {
	return r.used + 32*uint64(r.hits)
}

func (c *stmtConn) discardFree(query string, index int) {
	list := c.free[query]
	_ = list[index].Close()
	copy(list[index:], list[index+1:])
	list[len(list)-1] = nil
	c.freeEntries--
	c.freeOverhead -= 2*len(query) + 512
	if len(list) == 1 {
		delete(c.free, query)
		delete(c.rank, query)
	} else {
		c.free[query] = list[:len(list)-1]
	}
}

// The main pool can use every general reservation before a catalogue reader
// opens. Give read-only pools their own bounded share. The interactive,
// metadata and credential pools have at most 16, 8 and 4 connections.
const readerStmtCacheConnections = 28
const readerStmtCacheBytes = 1 << 20

func (c *stmtConn) cacheBudget() (*stmtCacheQuota, int, int) {
	if c.readOnlyPool {
		return &readerStmtReservations, readerStmtCacheConnections, readerStmtCacheBytes
	}
	return &stmtReservations, stmtCacheConnections, stmtCacheBytes
}

// release returns stmt to the cache. reused means it was taken from the
// cache, so the connection's statement memory was measured with it in the
// cache already: only a newly prepared statement adds memory, and only then
// is the whole connection measured. SQLite measures by walking every
// statement the connection holds, which made each query's release cost
// grow with the cache.
func (c *stmtConn) release(query string, stmt driver.Stmt, reused bool) {
	if sqliteWorkAccounts.Load() != 0 {
		c.accountWork(query)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	status, ok := c.inner.(sqlite.DBStatus)
	overhead := 2*len(query) + 512
	quota, connections, maxBytes := c.cacheBudget()
	if !ok || overhead >= maxBytes {
		_ = stmt.Close()
		return
	}
	if !c.reserved {
		quota.Lock()
		if quota.count < connections {
			quota.count++
			c.reserved = true
		}
		quota.Unlock()
		if !c.reserved {
			_ = stmt.Close()
			return
		}
	}
	if c.free == nil {
		c.free = map[string][]driver.Stmt{}
	}
	if c.rank == nil {
		c.rank = map[string]stmtRank{}
	}
	if len(c.free[query]) >= stmtPoolCap {
		_ = stmt.Close()
		return
	}
	c.free[query] = append(c.free[query], stmt)
	c.freeEntries++
	c.freeOverhead += overhead
	c.clock++
	// Age old popularity so formerly hot shapes do not permanently crowd out
	// a new working set. Repeatedly used statements remain protected from a
	// stream of single-use IN-list shapes.
	if c.clock%1024 == 0 {
		for q, rank := range c.rank {
			rank.hits /= 2
			c.rank[q] = rank
		}
	}
	r := c.rank[query]
	r.used = c.clock
	c.rank[query] = r
	if reused && c.freeEntries <= stmtCacheEntries {
		return
	}
	for {
		bytes, _, err := status.Status(sqlite.DBStatusStmtUsed, false)
		if err != nil {
			c.discardFree(query, len(c.free[query])-1)
			break
		}
		if c.freeEntries <= stmtCacheEntries && bytes+c.freeOverhead <= maxBytes {
			break
		}
		var victim string
		var priority uint64
		found := false
		for q, list := range c.free {
			// Admit the returned statement before it has any cache hits.
			// Older copies of the same SQL are still eligible.
			if len(list) == 0 || (q == query && len(list) == 1) {
				continue
			}
			p := c.rank[q].evictionPriority()
			if !found || p < priority {
				victim, priority, found = q, p, true
			}
		}
		if !found {
			// The statement cannot fit even after all eligible entries
			// have been removed. Keep the hard memory limit.
			c.discardFree(query, len(c.free[query])-1)
			break
		}
		index := len(c.free[victim]) - 1
		if victim == query {
			index--
		}
		c.discardFree(victim, index)
	}
	// A connection with no reusable statement must not hold a process-wide
	// reservation and starve connections which could use one.
	if c.freeEntries == 0 {
		clear(c.free)
		clear(c.rank)
		quota.Lock()
		quota.count--
		quota.Unlock()
		c.reserved = false
	}
}

func (c *stmtConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *stmtConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	// BEGIN IMMEDIATE is where a writer waits for SQLite's write lock.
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
	gated := c.gate != nil && !opts.ReadOnly
	if gated {
		if err := c.gate.acquire(ctx); err != nil {
			return nil, err
		}
	}
	var tx driver.Tx
	var err error
	if begin, ok := c.inner.(driver.ConnBeginTx); ok {
		tx, err = begin.BeginTx(ctx, opts)
	} else {
		tx, err = c.inner.Begin() //nolint:staticcheck // driver wrapper: fall back to the inner driver's legacy method
	}
	err = c.observeIO(err)
	if err == nil && !opts.ReadOnly {
		if rec := recorderFrom(ctx); rec != nil {
			rec.beganWrite()
		}
	}
	if !gated {
		return tx, err
	}
	if err != nil {
		c.gate.release()
		return nil, err
	}
	c.inTx = true
	return gatedTx{Tx: tx, conn: c}, nil
}

func (c *stmtConn) ResetSession(ctx context.Context) error {
	if reset, ok := c.inner.(driver.SessionResetter); ok {
		if err := c.observeIO(reset.ResetSession(ctx)); err != nil {
			return err
		}
	}
	if !c.readOnlyPool && !c.sessionReady {
		c.sessionReady = runSQLiteSessionSetups(ctx, c.inner)
	}
	return nil
}

func (c *stmtConn) Ping(ctx context.Context) error {
	if ping, ok := c.inner.(driver.Pinger); ok {
		return c.observeIO(ping.Ping(ctx))
	}
	return nil
}

func (c *stmtConn) IsValid() bool {
	if valid, ok := c.inner.(driver.Validator); ok && !valid.IsValid() {
		if c.backgroundRetire {
			c.discarded.Store(true)
		}
		return false
	}
	return true
}

func (c *stmtConn) Close() error {
	if c.backgroundRetire && c.discarded.Load() {
		return retireSQLiteConnection(c.closeNative)
	}
	return c.closeNative()
}

func (c *stmtConn) observeIO(err error) error {
	if c.backgroundRetire && errors.Is(err, driver.ErrBadConn) {
		c.discarded.Store(true)
	}
	return c.gate.observeIO(err)
}

func (c *stmtConn) closeNative() error {
	c.mu.Lock()
	for _, list := range c.free {
		for _, stmt := range list {
			_ = stmt.Close()
		}
	}
	c.free = map[string][]driver.Stmt{}
	c.rank = nil
	c.freeEntries = 0
	c.freeOverhead = 0
	if c.reserved {
		quota, _, _ := c.cacheBudget()
		quota.Lock()
		quota.count--
		quota.Unlock()
		c.reserved = false
	}
	c.mu.Unlock()

	return c.gate.observeIO(c.inner.Close())
}

type stmtHold struct {
	owner  *stmtConn
	query  string
	inner  driver.Stmt
	reused bool
	// transient statements were prepared from rewritten text and are closed
	// instead of being cached under the original.
	transient bool
}

func (s stmtHold) Close() error {
	if s.transient {
		if sqliteWorkAccounts.Load() != 0 {
			s.owner.accountWork(s.query)
		}
		return s.inner.Close()
	}
	s.owner.release(s.query, s.inner, s.reused)
	return nil
}

func (s stmtHold) NumInput() int { return s.inner.NumInput() }

func (s stmtHold) Exec(args []driver.Value) (driver.Result, error) {
	return s.inner.Exec(args) //nolint:staticcheck // driver.Stmt requires Exec; delegate to the inner statement
}

func (s stmtHold) Query(args []driver.Value) (driver.Rows, error) {
	return s.inner.Query(args) //nolint:staticcheck // driver.Stmt requires Query; delegate to the inner statement
}

func (s stmtHold) ExecContext(ctx context.Context, args []driver.NamedValue) (_ driver.Result, err error) {
	defer func() { s.owner.observeIO(err) }()
	kind := classifySQL(s.query, false)
	release, err := s.owner.admitWrite(ctx, kind)
	if err != nil {
		return nil, err
	}
	defer release()
	rec := recorderFrom(ctx)
	signal := slowSignalsEnabled(ctx)
	if rec == nil && !signal {
		return s.exec(ctx, args)
	}
	start := time.Now()
	open := trackStatement(rec, s.query, start)
	res, err := s.exec(ctx, args)
	d := time.Since(start)
	if rec != nil {
		finishStatement(rec, open, s.query, 0, d)
		rec.addSQLCounts(statementCounts(s.query, false))
	}
	if signal {
		logSlowQuery(ctx, "exec", s.query, d)
	}
	return res, err
}

func (s stmtHold) exec(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if exec, ok := s.inner.(driver.StmtExecContext); ok {
		return exec.ExecContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i := range args {
		values[i] = args[i].Value
	}
	return s.inner.Exec(values) //nolint:staticcheck // driver wrapper: fall back to the inner driver's legacy method
}

func (s stmtHold) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	kind := classifySQL(s.query, false)
	gated := s.owner.gate != nil && !s.owner.inTx && kind&sqliteWriter != 0
	release, err := s.owner.admitWrite(ctx, kind)
	if err != nil {
		return nil, err
	}
	rows, err := s.queryRows(ctx, args)
	if err != nil {
		release()
		return nil, s.owner.observeIO(err)
	}
	if s.owner.gate != nil {
		rows = ioRows{rowsExtras: rowsExtras{rows}, observe: s.owner.observeIO}
	}
	if gated {
		return &gatedRows{rowsExtras: rowsExtras{rows}, release: release}, nil
	}
	return rows, nil
}

func (s stmtHold) queryRows(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rec := recorderFrom(ctx)
	signal := slowSignalsEnabled(ctx)
	if rec == nil && !signal {
		return s.run(ctx, args)
	}
	start := time.Now()
	open := trackStatement(rec, s.query, start)
	rows, err := s.run(ctx, args)
	d := time.Since(start)
	if signal {
		logSlowQuery(ctx, "query", s.query, d)
	}
	if rec != nil {
		rec.addSQLCounts(statementCounts(s.query, false))
		if err != nil {
			finishStatement(rec, open, s.query, 0, d)
			return nil, err
		}
		return countRows(rows, rec, s.query, d, open), nil
	}
	return rows, err
}

func (s stmtHold) run(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if query, ok := s.inner.(driver.StmtQueryContext); ok {
		return query.QueryContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i := range args {
		values[i] = args[i].Value
	}
	return s.inner.Query(values) //nolint:staticcheck // driver wrapper: fall back to the inner driver's legacy method
}
