package store

import (
	"container/list"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"
)

// sqlitePoolConnector configures trusted store PRAGMAs on each connection
// before handing it to SQL, with the checkout's context.
type sqlitePoolConnector struct {
	dsn      string
	pragmas  []string
	readOnly bool
	// plans makes each connection of a read-only pool able to plan the
	// statements of commit work; see OpenSQLitePlanReader.
	plans bool
	// conns holds the connections of a read/write pool, which hands
	// database/sql checkouts that take one at first use. A read-only pool
	// has none: database/sql pools its connections itself.
	conns *sqliteConns
	// closeInline closes a faulted connection in the caller's goroutine,
	// as a database opened by name always has.
	closeInline bool
}

func (c *sqlitePoolConnector) Driver() driver.Driver {
	return sqliteCachedDriver
}

func (c *sqlitePoolConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.conns != nil {
		return &stmtConn{pool: c.conns}, nil
	}
	conn, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	return &stmtConn{sqliteConn: conn}, nil
}

// Close runs when the database is closed.
func (c *sqlitePoolConnector) Close() error {
	if c.conns == nil {
		return nil
	}
	return c.conns.close()
}

func (c *sqlitePoolConnector) open(ctx context.Context) (*sqliteConn, error) {
	sc, err := sqliteCachedDriver.open(c.dsn)
	if err != nil {
		return nil, err
	}
	sc.backgroundRetire = !c.closeInline
	sc.readOnlyPool = c.readOnly
	if c.conns != nil {
		sc.mmapSuspended = c.conns.suspendMmap.Load()
	}
	discard := func() {
		if ctx.Err() != nil && sc.backgroundRetire {
			_ = retireSQLiteConnection(sc.closeNative)
		} else {
			_ = sc.closeNative()
		}
	}
	exec := sc.inner.(driver.ExecerContext)
	for _, pragma := range c.pragmas {
		if sc.mmapSuspended && strings.HasPrefix(pragma, "mmap_size(") {
			pragma = "mmap_size(0)"
		}
		if _, err := exec.ExecContext(ctx, "PRAGMA "+pragma, nil); err != nil {
			discard()
			return nil, fmt.Errorf("configure SQLite %s: %w", pragma, sc.gate.observeIO(err))
		}
	}
	// Session setup runs after the pragmas: changing temp_store drops
	// the connection's TEMP schema, which would wipe anything a setup
	// installed during Open.
	switch {
	case !c.readOnly:
		sc.setupSession(ctx)
	case c.plans:
		if err := sc.setupPlanSession(ctx); err != nil {
			discard()
			return nil, sc.gate.observeIO(err)
		}
	}
	// The pragmas and the session reload the schema.
	sc.settleWork()
	return sc, nil
}

func openSQLitePool(dsn string, connections int, readOnly bool, pragmas ...string) *sql.DB {
	return openSQLiteConnector(&sqlitePoolConnector{dsn: dsn, pragmas: pragmas, readOnly: readOnly}, connections)
}

func openSQLiteConnector(connector *sqlitePoolConnector, connections int) *sql.DB {
	dsn, readOnly := connector.dsn, connector.readOnly
	if gate := gateFor(dsn); gate != nil && !readOnly {
		// database/sql does not limit the checkouts: a checkout is not a
		// connection until it runs something, and connections bounds those.
		connector.conns = newSQLiteConns(connector.open, gate, connections)
		db := sql.OpenDB(connector)
		key := weak.Make(db)
		sqlitePools.Store(key, connector.conns)
		runtime.AddCleanup(db, func(k weak.Pointer[sql.DB]) { sqlitePools.Delete(k) }, key)
		return db
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)
	db.SetConnMaxIdleTime(sqliteConnIdleTime)
	return db
}

var sqlitePools sync.Map // weak.Pointer[sql.DB] -> *sqliteConns

func sqlitePoolOf(db *sql.DB) *sqliteConns {
	if db == nil {
		return nil
	}
	if pool, ok := sqlitePools.Load(weak.Make(db)); ok {
		return pool.(*sqliteConns)
	}
	return nil
}

// PoolWaitTime is how long callers have waited, in total, for one of db's
// connections. The SQLite read/write pool hands out its connections itself,
// so database/sql's own count misses that wait.
func PoolWaitTime(db *sql.DB) time.Duration {
	if db == nil {
		return 0
	}
	wait := db.Stats().WaitDuration
	if pool := sqlitePoolOf(db); pool != nil {
		wait += time.Duration(pool.waited.Load())
	}
	return wait
}

// sqliteConns is the connections of a database file's read/write pool.
//
// database/sql takes a connection out of its pool before it calls the
// driver, and the driver is where a SQLite writer waits for its turn at the
// write gate. With connections pooled there, every queued writer held one
// while it waited, and a burst of writers left none for reads. Here a
// checkout takes its connection only when it runs something, and a writer
// takes its turn first (stmtConn.admitWrite, stmtConn.BeginTx). The writers
// queue at the gate holding nothing, and the connections serve the writer
// whose turn it is and the reads.
//
// Nothing here runs on a timer. A connection that has sat idle for
// sqliteConnIdleTime is closed when a later one comes back.
type sqliteConns struct {
	open        func(context.Context) (*sqliteConn, error)
	gate        *writeGate
	capacity    int
	suspendMmap atomic.Bool

	mu sync.Mutex
	// idle is the connections nobody holds, most recently used last. The
	// last one is taken first, so a quiet pool keeps few connections warm.
	idle []*sqliteConn
	// live counts connections that are open or being opened.
	live    int
	waiting list.List // of *connWaiter, next to be served first
	closed  bool

	waited atomic.Int64 // nanoseconds, like sql.DBStats.WaitDuration
}

// connWaiter receives a connection, or nil for leave to open one. The
// channel is closed when the pool is.
type connWaiter struct{ ready chan *sqliteConn }

// errSQLiteClosed reads as database/sql's own error for a closed database.
var errSQLiteClosed = errors.New("sql: database is closed")

func newSQLiteConns(open func(context.Context) (*sqliteConn, error), gate *writeGate, capacity int) *sqliteConns {
	return &sqliteConns{open: open, gate: gate, capacity: max(capacity, 1)}
}

// take returns a connection for the caller alone. A caller that has to wait
// is served in arrival order, except the writer holding the gate's turn,
// which goes first: the gate serves nobody else until that writer has run.
func (p *sqliteConns) take(ctx context.Context, writer bool) (*sqliteConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errSQLiteClosed
	}
	if n := len(p.idle); n > 0 {
		i := n - 1
		if writer {
			// While an online move's capture changes, the writer takes a
			// connection that already has the current one, so it installs
			// none in its turn (online_move_capture.go).
			if want := p.gate.currentCapture(); p.idle[i].capture != want {
				if j := slices.IndexFunc(p.idle, func(c *sqliteConn) bool { return c.capture == want }); j >= 0 {
					i = j
				}
			}
		}
		conn := p.idle[i]
		p.idle = slices.Delete(p.idle, i, i+1)
		p.mu.Unlock()
		return p.ready(ctx, conn)
	}
	if p.live < p.capacity {
		p.live++
		p.mu.Unlock()
		return p.openOne(ctx)
	}
	w := &connWaiter{ready: make(chan *sqliteConn, 1)}
	var entry *list.Element
	if writer {
		entry = p.waiting.PushFront(w)
	} else {
		entry = p.waiting.PushBack(w)
	}
	p.mu.Unlock()

	start := time.Now()
	censusPoolWait(ctx)
	finish := trackQueryWait(ctx, poolAcquire)
	waited := func() {
		p.waited.Add(int64(time.Since(start)))
		if finish != nil {
			finish()
		}
	}
	select {
	case conn, ok := <-w.ready:
		waited()
		return p.served(ctx, conn, ok)
	case <-ctx.Done():
		waited()
		p.mu.Lock()
		select {
		case conn, ok := <-w.ready:
			// Served as the caller gave up: pass it on.
			p.mu.Unlock()
			switch {
			case conn != nil:
				_ = p.put(conn, true)
			case ok:
				p.drop()
			}
		default:
			p.waiting.Remove(entry)
			p.mu.Unlock()
		}
		return nil, ctx.Err()
	}
}

func (p *sqliteConns) served(ctx context.Context, conn *sqliteConn, ok bool) (*sqliteConn, error) {
	switch {
	case !ok:
		return nil, errSQLiteClosed
	case conn == nil:
		return p.openOne(ctx)
	}
	return p.ready(ctx, conn)
}

// ready prepares a connection that has served another checkout for this one.
func (p *sqliteConns) ready(ctx context.Context, conn *sqliteConn) (*sqliteConn, error) {
	conn.closeLate()
	if err := conn.resetSession(ctx); err != nil {
		// It was idle: closing it ends no read, so it is no event for the
		// WAL reclaimer, whose own checkout may be the one asking.
		_ = p.takeBack(conn, false)
		return nil, err
	}
	return conn, nil
}

func (p *sqliteConns) openOne(ctx context.Context) (*sqliteConn, error) {
	// A request's trace counts opening a connection as pool acquire, like
	// waiting for one.
	censusPoolOpen(ctx)
	if finish := trackQueryWait(ctx, poolAcquire); finish != nil {
		defer finish()
	}
	conn, err := p.open(ctx)
	if err != nil {
		p.drop()
		return nil, err
	}
	return conn, nil
}

// drop gives up a connection's place in the pool. A caller waiting for a
// connection gets leave to open one in that place.
func (p *sqliteConns) drop() {
	p.mu.Lock()
	p.dropLocked()
	p.mu.Unlock()
}

func (p *sqliteConns) dropLocked() {
	p.live--
	if p.closed || p.live >= p.capacity {
		return
	}
	if front := p.waiting.Front(); front != nil {
		p.live++
		p.waiting.Remove(front).(*connWaiter).ready <- nil
	}
}

// put takes a connection back from its holder. keep says it can serve
// another checkout; otherwise it is closed. Whatever the connection read has
// ended, so a WAL that reader held may be truncated now (see wal_hold.go).
func (p *sqliteConns) put(conn *sqliteConn, keep bool) error {
	defer p.gate.kickReclaim()
	return p.takeBack(conn, keep)
}

func (p *sqliteConns) closeAbandonedWriter(conn *sqliteConn) error {
	err := conn.closeNative()
	p.mu.Lock()
	p.dropLocked()
	p.mu.Unlock()
	return err
}

// takeBack is put without the word to the WAL reclaimer. The reclaimer gives
// its own connection back this way: its work is not a reader ending.
func (p *sqliteConns) takeBack(conn *sqliteConn, keep bool) error {
	now := time.Now()
	p.mu.Lock()
	if !keep || p.closed || conn.mmapSuspended != p.suspendMmap.Load() {
		p.dropLocked()
		p.mu.Unlock()
		return conn.close()
	}
	if front := p.waiting.Front(); front != nil {
		p.waiting.Remove(front).(*connWaiter).ready <- conn
		p.mu.Unlock()
		return nil
	}
	conn.idleSince = now
	p.idle = append(p.idle, conn)
	if conn.capture != p.gate.currentCapture() {
		// Off any caller's path, it takes the online move's current capture.
		defer p.gate.kickCapture()
	}
	// The longest idle connections are first. Close those nobody has
	// needed for sqliteConnIdleTime, as database/sql's idle cleaner did.
	var quiet []*sqliteConn
	for len(p.idle) > 1 && now.Sub(p.idle[0].idleSince) >= sqliteConnIdleTime {
		quiet = append(quiet, p.idle[0])
		p.idle[0] = nil
		p.idle = p.idle[1:]
		p.live--
	}
	p.mu.Unlock()
	for _, old := range quiet {
		// Off the request path, like a faulted connection.
		_ = retireSQLiteConnection(old.closeNative)
	}
	return nil
}

// SuspendSQLiteMmapForUpgrade retires connections with the previous mmap
// setting as they return. On Windows another handle's mapping can make
// SQLite's checkpoint report success without truncating the main file.
func SuspendSQLiteMmapForUpgrade(db *sql.DB, suspend bool) {
	if runtime.GOOS != "windows" {
		return
	}
	if p := sqlitePoolOf(db); p != nil && p.suspendMmap.Swap(suspend) != suspend {
		p.closeIdle()
	}
}

// closeIdle closes the connections nobody holds, in the caller's goroutine.
func (p *sqliteConns) closeIdle() {
	p.mu.Lock()
	idle := p.idle
	p.idle = nil
	p.live -= len(idle)
	p.mu.Unlock()
	for _, conn := range idle {
		_ = conn.closeNative()
	}
}

// isClosed reports whether the pool has ended.
func (p *sqliteConns) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// close ends the pool. Idle connections are closed before it returns; one
// that is still in use is closed when its checkout is.
func (p *sqliteConns) close() error {
	defer p.gate.kickReclaim()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	idle := p.idle
	p.idle = nil
	p.live -= len(idle)
	for front := p.waiting.Front(); front != nil; front = p.waiting.Front() {
		close(p.waiting.Remove(front).(*connWaiter).ready)
	}
	p.mu.Unlock()
	var err error
	for _, conn := range idle {
		err = errors.Join(err, conn.closeNative())
	}
	return err
}

// Retire handles discarded by database/sql and canceled opens off the
// request path. Explicit shutdown stays synchronous. Bound the backlog so
// an unhealthy database cannot leave an unbounded number of handles open.
// The closer goroutine runs only while handles are queued and exits once
// the backlog is empty, so no goroutine outlives the work it was given.
var sqliteRetired struct {
	mu      sync.Mutex
	queue   []func() error
	running bool
}

func retireSQLiteConnection(closeNative func() error) error {
	r := &sqliteRetired
	r.mu.Lock()
	if len(r.queue) >= sqliteIdleConns {
		r.mu.Unlock()
		return closeNative()
	}
	r.queue = append(r.queue, closeNative)
	start := !r.running
	r.running = true
	r.mu.Unlock()
	if start {
		go drainRetiredSQLiteConnections()
	}
	return nil
}

func drainRetiredSQLiteConnections() {
	r := &sqliteRetired
	for {
		r.mu.Lock()
		if len(r.queue) == 0 {
			r.running = false
			r.queue = nil
			r.mu.Unlock()
			return
		}
		closeNative := r.queue[0]
		r.queue[0] = nil
		r.queue = r.queue[1:]
		r.mu.Unlock()
		_ = closeNative()
	}
}
