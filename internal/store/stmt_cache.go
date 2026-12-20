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

// Open opens a connection that its caller keeps for life. database/sql opens
// through OpenConnector.
func (d *stmtDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.open(name)
	if err != nil {
		return nil, err
	}
	// A new connection may be used before its first ResetSession.
	conn.sessionReady = runSQLiteSessionSetups(context.Background(), conn.inner)
	return &stmtConn{sqliteConn: conn}, nil
}

// OpenConnector gives a database file opened by name the store's own pool:
// its writers take their turn before they take a connection (sqliteConns).
// An in-memory database lives in its one connection and has no turns.
func (d *stmtDriver) OpenConnector(name string) (driver.Connector, error) {
	gate := gateFor(name)
	if gate == nil {
		return ownedSQLiteConnector{driver: d, dsn: name}, nil
	}
	connector := &sqlitePoolConnector{dsn: name, closeInline: true}
	connector.conns = newSQLiteConns(connector.open, gate, sqliteIdleConns)
	return connector, nil
}

func (d *stmtDriver) open(name string) (*sqliteConn, error) {
	gate := gateFor(name)
	inner, err := d.inner.Open(name)
	if err != nil {
		return nil, gate.observeIO(err)
	}
	return &sqliteConn{inner: inner, free: map[string][]driver.Stmt{}, gate: gate}, nil
}

// ownedSQLiteConnector opens connections that are their own database.
type ownedSQLiteConnector struct {
	driver *stmtDriver
	dsn    string
}

func (c ownedSQLiteConnector) Driver() driver.Driver { return c.driver }

func (c ownedSQLiteConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open(c.dsn)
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

// sqliteConn is one SQLite connection: the native handle and the statements
// prepared on it. Whoever holds it has it to itself, as database/sql uses a
// connection from one goroutine at a time.
type sqliteConn struct {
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
	// the database.
	gate *writeGate
	// sessionReady records that the registered SQLite session setups
	// have installed their connection-local state on inner.
	sessionReady bool
	// idleSince is when the read/write pool got the connection back.
	idleSince time.Time
	// late holds statements closed after their checkout gave the connection
	// back. Its next holder finalizes them: until then nothing else may
	// touch the native handle, which SQLite opens without its own mutex.
	lateMu  sync.Mutex
	late    []driver.Stmt
	hasLate atomic.Bool
	shut    bool
}

// stmtConn is one database/sql checkout of a SQLite connection.
//
// On the read/write pool of a database file (pool is set) a checkout starts
// with no connection. It takes one when it first runs something, and a
// write takes its turn at the gate before that: a writer waiting for its
// turn holds no connection, so every connection is free for statements that
// can run. database/sql uses such a checkout once; Close gives its connection
// to the next. Everywhere else (an in-memory database, a read-only pool) the
// checkout owns its connection for life and database/sql pools the pair.
type stmtConn struct {
	// sqliteConn is the connection the checkout runs on, nil until a pooled
	// checkout has taken one. Its fields are reached through the checkout
	// (c.inner, c.gate) by code that holds a checkout it has already used.
	*sqliteConn
	pool *sqliteConns
	// inTx is set while this checkout's write transaction holds txGate.
	inTx   bool
	txGate *writeGate
	// returned records that database/sql handed the checkout back in good
	// standing, so its connection can serve another checkout.
	returned bool
	// retire closes the connection with the checkout instead of pooling it.
	retire bool
	closed bool
}

// fileGate is the gate of the database file the checkout belongs to.
func (c *stmtConn) fileGate() *writeGate {
	if c.sqliteConn != nil {
		return c.sqliteConn.gate
	}
	if c.pool != nil {
		return c.pool.gate
	}
	return nil
}

// writerGate is where a write on this checkout takes its turn. It is nil
// where writes take no turn: an in-memory database, and a read-only
// connection, which cannot write and so never queues behind writers.
func (c *stmtConn) writerGate() *writeGate {
	if c.sqliteConn != nil && c.sqliteConn.readOnlyPool {
		return nil
	}
	return c.fileGate()
}

// attach gives a checkout of the read/write pool its connection. writer
// says the checkout holds the writer's turn: the gate is idle until it runs,
// so it gets the next connection ahead of the checkouts waiting for one.
func (c *stmtConn) attach(ctx context.Context, writer bool) error {
	if c.sqliteConn != nil {
		return nil
	}
	if c.pool == nil || c.closed {
		return driver.ErrBadConn
	}
	conn, err := c.pool.take(ctx, writer)
	if err != nil {
		return err
	}
	c.sqliteConn = conn
	return nil
}

// native returns the checkout's connection, taking one from the pool when
// the checkout has not used one yet. sql.Conn.Raw callers use it to reach
// the SQLite handle.
func (c *stmtConn) native(ctx context.Context) (*sqliteConn, error) {
	if err := c.attach(ctx, false); err != nil {
		return nil, err
	}
	return c.sqliteConn, nil
}

func (c *stmtConn) endTx() {
	if c.inTx {
		gate := c.txGate
		c.inTx, c.txGate = false, nil
		gate.release()
	}
}

// admitWrite takes the writer's turn for one statement outside a
// transaction, and then the checkout's connection if it has none yet. The
// order is the point: a statement that has to wait for its turn waits
// holding no connection. release is nil when the statement takes no turn;
// otherwise it must be called when the statement is done.
func (c *stmtConn) admitWrite(ctx context.Context, kind statementKind) (release func(), err error) {
	gate := c.writerGate()
	if gate == nil || c.inTx || kind&sqliteWriter == 0 || ctx.Value(checkpointFenceKey{}) == gate {
		return nil, c.attach(ctx, false)
	}
	if err := gate.acquire(ctx); err != nil {
		return nil, err
	}
	if err := c.attach(ctx, true); err != nil {
		gate.release()
		return nil, err
	}
	return gate.release, nil
}

func (c *stmtConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *stmtConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	kind := classifySQL(query, false)
	if c.sqliteConn == nil {
		if kind&sqliteWriter != 0 {
			// Preparing needs a connection. A write gets its connection
			// after its turn, so it is prepared when it runs.
			return queuedWrite{conn: c, query: query, kind: kind}, nil
		}
		if err := c.attach(ctx, false); err != nil {
			return nil, err
		}
	}
	return c.sqliteConn.prepare(ctx, c, query, kind)
}

func (c *sqliteConn) prepare(ctx context.Context, owner *stmtConn, query string, kind statementKind) (driver.Stmt, error) {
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
		return stmtHold{owner: owner, conn: c, query: query, inner: stmt, kind: kind, reused: true}, nil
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
			return stmtHold{owner: owner, conn: c, query: query, inner: prepared, kind: kind, transient: true}, nil
		}
	}
	if err != nil {
		return nil, c.observeIO(err)
	}
	return stmtHold{owner: owner, conn: c, query: query, inner: prepared, kind: kind}, nil
}

// Each hit buys a bounded amount of recency. A hot statement survives a
// stream of one-offs, but a previously hot statement becomes a victim when
// it has gone unused for long enough.
func (r stmtRank) evictionPriority() uint64 {
	return r.used + 32*uint64(r.hits)
}

func (c *sqliteConn) discardFree(query string, index int) {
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

func (c *sqliteConn) cacheBudget() (*stmtCacheQuota, int, int) {
	if c.readOnlyPool {
		return &readerStmtReservations, readerStmtCacheConnections, readerStmtCacheBytes
	}
	return &stmtReservations, stmtCacheConnections, stmtCacheBytes
}

// releaseStmt returns stmt to the cache. reused means it was taken from the
// cache, so the connection's statement memory was measured with it in the
// cache already: only a newly prepared statement adds memory, and only then
// is the whole connection measured. SQLite measures by walking every
// statement the connection holds, which made each query's release cost
// grow with the cache.
func (c *sqliteConn) releaseStmt(query string, stmt driver.Stmt, reused bool) {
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
	// Waiting for a connection is pool wait, counted by the pool.
	var connWait time.Duration
	if rec != nil || signal {
		start := time.Now()
		defer func() {
			d := time.Since(start) - connWait
			if rec != nil {
				rec.waited(d)
			}
			if signal {
				logSlowTxBegin(ctx, d)
			}
		}()
	}
	gate := c.writerGate()
	gated := gate != nil && !opts.ReadOnly
	if gated {
		// The turn comes first: a writer queued here holds no connection.
		if err := gate.acquire(ctx); err != nil {
			return nil, err
		}
	}
	if c.sqliteConn == nil {
		start := time.Now()
		err := c.attach(ctx, gated)
		connWait = time.Since(start)
		if err != nil {
			if gated {
				gate.release()
			}
			return nil, err
		}
	}
	conn := c.sqliteConn
	var tx driver.Tx
	var err error
	if begin, ok := conn.inner.(driver.ConnBeginTx); ok {
		tx, err = begin.BeginTx(ctx, opts)
	} else {
		tx, err = conn.inner.Begin() //nolint:staticcheck // driver wrapper: fall back to the inner driver's legacy method
	}
	err = conn.observeIO(err)
	if err == nil && !opts.ReadOnly {
		if rec := recorderFrom(ctx); rec != nil {
			rec.beganWrite()
		}
	}
	if !gated {
		return tx, err
	}
	if err != nil {
		gate.release()
		return nil, err
	}
	c.inTx, c.txGate = true, gate
	return gatedTx{Tx: tx, conn: c}, nil
}

func (c *stmtConn) ResetSession(ctx context.Context) error {
	if c.sqliteConn == nil {
		return nil
	}
	return c.sqliteConn.resetSession(ctx)
}

// resetSession readies a connection that has been used before for its next
// checkout.
func (c *sqliteConn) resetSession(ctx context.Context) error {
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
	if err := c.attach(ctx, false); err != nil {
		return err
	}
	if ping, ok := c.sqliteConn.inner.(driver.Pinger); ok {
		return c.sqliteConn.observeIO(ping.Ping(ctx))
	}
	return nil
}

// IsValid is database/sql's question before it keeps a checkout for reuse.
// A checkout of the read/write pool is used once: it answers no, and Close
// hands its connection to the pool.
func (c *stmtConn) IsValid() bool {
	if c.pool != nil {
		c.returned = true
		return false
	}
	return c.sqliteConn.valid()
}

func (c *sqliteConn) valid() bool {
	if valid, ok := c.inner.(driver.Validator); ok && !valid.IsValid() {
		if c.backgroundRetire {
			c.discarded.Store(true)
		}
		return false
	}
	return true
}

func (c *stmtConn) Close() error {
	if c.pool == nil {
		return c.sqliteConn.close()
	}
	conn := c.sqliteConn
	c.sqliteConn, c.closed = nil, true
	if c.inTx {
		// database/sql dropped the checkout with its transaction open.
		// Closing the connection rolls it back.
		c.endTx()
		c.returned = false
	}
	if conn == nil {
		return nil
	}
	// database/sql keeps a connection it has validated; so does the pool.
	return c.pool.put(conn, c.returned && !c.retire && conn.valid())
}

// retireWithCheckout closes the pool's idle connections now and this
// checkout's connection when the checkout closes, in the caller's goroutine,
// so no SQLite handle on the file is left open behind it.
func (c *stmtConn) retireWithCheckout() {
	if c.pool == nil {
		return
	}
	c.retire = true
	c.pool.closeIdle()
}

func (c *stmtConn) observeIO(err error) error {
	if c.sqliteConn != nil {
		return c.sqliteConn.observeIO(err)
	}
	return c.fileGate().observeIO(err)
}

func (c *sqliteConn) observeIO(err error) error {
	if c.backgroundRetire && errors.Is(err, driver.ErrBadConn) {
		c.discarded.Store(true)
	}
	return c.gate.observeIO(err)
}

// close closes a connection database/sql or the pool has finished with. A
// handle dropped for a fault is closed off the request path.
func (c *sqliteConn) close() error {
	if c.backgroundRetire && c.discarded.Load() {
		return retireSQLiteConnection(c.closeNative)
	}
	return c.closeNative()
}

// closeLater leaves stmt for the connection's next holder to finalize.
func (c *sqliteConn) closeLater(stmt driver.Stmt) {
	c.lateMu.Lock()
	// Closing the connection finalized every statement prepared on it.
	if !c.shut {
		c.late = append(c.late, stmt)
		c.hasLate.Store(true)
	}
	c.lateMu.Unlock()
}

// closeLate finalizes the statements left by closeLater. The caller holds
// the connection.
func (c *sqliteConn) closeLate() {
	if !c.hasLate.Load() {
		return
	}
	c.lateMu.Lock()
	late := c.late
	c.late = nil
	c.hasLate.Store(false)
	c.lateMu.Unlock()
	for _, stmt := range late {
		_ = stmt.Close()
	}
}

func (c *sqliteConn) closeNative() error {
	c.lateMu.Lock()
	late := c.late
	c.late, c.shut = nil, true
	c.hasLate.Store(false)
	c.lateMu.Unlock()
	for _, stmt := range late {
		_ = stmt.Close()
	}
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
	owner *stmtConn
	// conn is the connection the statement was prepared on.
	conn   *sqliteConn
	query  string
	inner  driver.Stmt
	kind   statementKind
	reused bool
	// transient statements were prepared from rewritten text and are closed
	// instead of being cached under the original.
	transient bool
}

func (s stmtHold) Close() error {
	if s.owner.sqliteConn != s.conn {
		// The checkout has closed and its connection may be running another
		// checkout's statement (a statement prepared on a pinned connection
		// and closed after it). Its next holder finalizes this one.
		s.conn.closeLater(s.inner)
		return nil
	}
	if s.transient {
		if sqliteWorkAccounts.Load() != 0 {
			s.conn.accountWork(s.query)
		}
		return s.inner.Close()
	}
	s.conn.releaseStmt(s.query, s.inner, s.reused)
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
	defer func() { s.conn.observeIO(err) }()
	release, err := s.owner.admitWrite(ctx, s.kind)
	if err != nil {
		return nil, err
	}
	if release != nil {
		defer release()
	}
	return s.execute(ctx, args)
}

// execute runs a statement whose turn, if it needs one, is already held.
func (s stmtHold) execute(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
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
	release, err := s.owner.admitWrite(ctx, s.kind)
	if err != nil {
		return nil, err
	}
	rows, err := s.rows(ctx, args)
	if err != nil {
		if release != nil {
			release()
		}
		return nil, err
	}
	if release != nil {
		return &gatedRows{rowsExtras: rowsExtras{rows}, release: release}, nil
	}
	return rows, nil
}

// rows runs a query whose turn, if it needs one, is already held.
func (s stmtHold) rows(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := s.queryRows(ctx, args)
	if err != nil {
		return nil, s.conn.observeIO(err)
	}
	if s.conn.gate != nil {
		rows = ioRows{rowsExtras: rowsExtras{rows}, observe: s.conn.observeIO}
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

// queuedWrite is a write outside a transaction on a checkout that holds no
// connection yet. Preparing it needs a connection, and the write gets its
// connection only after its turn at the gate, so it is prepared, from the
// connection's statement cache, each time it runs.
type queuedWrite struct {
	conn  *stmtConn
	query string
	kind  statementKind
}

func (s queuedWrite) Close() error { return nil }

// NumInput is unknown before the statement is prepared; the SQLite driver
// leaves the argument count to SQLite as well.
func (s queuedWrite) NumInput() int { return -1 }

func (s queuedWrite) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), namedValues(args))
}

func (s queuedWrite) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), namedValues(args))
}

func namedValues(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for i, value := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return named
}

// admitted takes the statement's turn and connection, in that order, and
// prepares it. done ends both.
func (s queuedWrite) admitted(ctx context.Context) (hold stmtHold, done func(), err error) {
	release, err := s.conn.admitWrite(ctx, s.kind)
	if err != nil {
		return stmtHold{}, nil, s.conn.observeIO(err)
	}
	stmt, err := s.conn.sqliteConn.prepare(ctx, s.conn, s.query, s.kind)
	if err != nil {
		if release != nil {
			release()
		}
		return stmtHold{}, nil, err
	}
	hold = stmt.(stmtHold)
	return hold, func() {
		_ = hold.Close()
		if release != nil {
			release()
		}
	}, nil
}

func (s queuedWrite) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	hold, done, err := s.admitted(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	res, err := hold.execute(ctx, args)
	return res, hold.conn.observeIO(err)
}

func (s queuedWrite) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	hold, done, err := s.admitted(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := hold.rows(ctx, args)
	if err != nil {
		done()
		return nil, err
	}
	// The turn and the prepared statement last until the rows are closed
	// (INSERT ... RETURNING).
	return &gatedRows{rowsExtras: rowsExtras{rows}, release: done}, nil
}
