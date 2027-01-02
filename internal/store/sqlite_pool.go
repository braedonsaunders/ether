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
	if sc.gate != nil {
		// A new connection reads the schema like one that finds it changed.
		leave, err := sc.gate.schema.enter(ctx, firstInLine(ctx))
		defer leave()
		if err != nil {
			discard()
			return nil, err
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
	sc.lookAtSchema(ctx)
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
		gate.schemaVersion.Store(0) // It can be another file at this place, with a lower one.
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
		for _, p := range pool.withSaves() {
			wait += time.Duration(p.waited.Load())
		}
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
	mu          *sync.Mutex // one for the pool and those beside it: a save stands in two lines
	// idle is the connections nobody holds, most recently used last. The
	// last one is taken first, so a quiet pool keeps few connections warm.
	idle []*sqliteConn
	// live counts connections that are open or being opened.
	live    int
	waiting list.List // of *connWaiter, next to be served first
	// opening ends the openings under way that no context of a caller ends
	// (openBeside). opened is closed when close waits for them and the last has ended.
	opening map[*connWaiter]context.CancelFunc
	opened  chan struct{}
	closed  bool
	// coming counts the openings whose connection is still to be handed over, set aside or
	// given up. It changes in the same hold of mu as that, so that this always holds: no
	// more callers wait than connections are idle or coming, or the pool is full. Those in
	// opening are there a moment longer.
	coming int
	// relying is how many people wait for one of those that was begun for somebody else.
	relying atomic.Int32
	// own counts the store's own work on a connection of this pool, which close ends
	// through life and waits for: nobody else knows of it.
	own  sync.WaitGroup
	life context.Context
	end  context.CancelFunc

	waited atomic.Int64 // nanoseconds, like sql.DBStats.WaitDuration
	// waitTold is when the log last said who has the connections (tellLongWait).
	waitTold atomic.Int64

	// saves are two small pools beside this one (KeepForSaves), and root their way back.
	saves atomic.Pointer[savePools]
	root  *sqliteConns
}

// connWaiter receives a connection, or nil for leave to open one. The
// channel is closed when the pool is.
type connWaiter struct {
	ready   chan *sqliteConn
	served  atomic.Bool // it left the line, for those who don't hold sqliteConns.mu
	opening bool        // one is being opened for it, so it needs no leave
	saves   bool        // it goes before those who only read
	// Guarded by sqliteConns.mu.
	places []connPlace  // where it stands: in one line, or for a save in two
	out    bool         // it left the line
	from   *sqliteConns // whose connection, or leave, it got
	err    error        // why that one could not be opened
}

type connPlace struct {
	pool  *sqliteConns
	entry *list.Element
}

// stand puts w in the line. The writer goes first, then what people press.
func (p *sqliteConns) stand(w *connWaiter, writer bool) *list.Element {
	var entry *list.Element
	switch {
	case writer:
		entry = p.waiting.PushFront(w)
	case w.saves:
		next := p.waiting.Front()
		for next != nil && next.Value.(*connWaiter).saves {
			next = next.Next()
		}
		if next == nil {
			entry = p.waiting.PushBack(w)
		} else {
			entry = p.waiting.InsertBefore(w, next)
		}
	default:
		entry = p.waiting.PushBack(w)
	}
	w.places = append(w.places, connPlace{p, entry})
	return entry
}

// takeWaiter takes entry out of the line, and out of the other that it stands in.
func (p *sqliteConns) takeWaiter(entry *list.Element) *connWaiter {
	w := entry.Value.(*connWaiter)
	for _, place := range w.places {
		place.pool.waiting.Remove(place.entry)
	}
	w.places, w.from, w.out = nil, p, true
	w.served.Store(true)
	return w
}

// errSQLiteClosed reads as database/sql's own error for a closed database.
var errSQLiteClosed = errors.New("sql: database is closed")

func newSQLiteConns(open func(context.Context) (*sqliteConn, error), gate *writeGate, capacity int) *sqliteConns {
	life, end := context.WithCancel(context.Background())
	return &sqliteConns{open: open, gate: gate, capacity: max(capacity, 1), mu: new(sync.Mutex), life: life, end: end}
}

// take returns a connection for the caller alone. A caller that has to wait
// is served in arrival order, except the writer holding the gate's turn,
// which goes first: the gate serves nobody else until that writer has run.
func (p *sqliteConns) take(ctx context.Context, writer bool) (*sqliteConn, error) {
	conn, _, err := p.takeAlso(ctx, writer, nil)
	return conn, err
}

// takeAlso is take for a save, which gets one of kept as well (takeForSave), and says
// which pool it is from.
func (p *sqliteConns) takeAlso(ctx context.Context, writer bool, kept *sqliteConns) (*sqliteConn, *sqliteConns, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if writer {
		ctx = withFirstInLine(ctx, always(true)) // everybody waits for it
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil, errSQLiteClosed
	}
	if kept != nil && kept.live < kept.capacity {
		kept.refillSoon()
	}
	for _, from := range [...]*sqliteConns{kept, p} {
		if from != nil && len(from.idle) > 0 {
			i := from.pick(writer)
			conn := from.idle[i]
			from.idle = slices.Delete(from.idle, i, i+1)
			p.openAheadLocked()
			p.mu.Unlock()
			conn, err := from.ready(ctx, conn)
			return conn, from, err
		}
	}
	w := &connWaiter{ready: make(chan *sqliteConn, 1), saves: writer || kept != nil}
	if kept != nil {
		kept.stand(w, writer)
	}
	// One that was begun for somebody who has left serves this caller. On a slow disk one
	// who tried again every second once left an opening behind each time, until those had
	// every place and all read the schema at once.
	if p.live < p.capacity && p.unclaimedLocked() <= 0 {
		p.live++
		if p.live > 1 || kept != nil {
			return p.openBeside(ctx, w, writer)
		}
		p.mu.Unlock()
		conn, err := p.openOne(ctx)
		return conn, p, err
	}
	if firstInLine(ctx)() {
		p.relying.Add(1)
		defer p.relying.Add(-1)
	}
	entry := p.stand(w, writer)
	p.mu.Unlock()

	start := time.Now()
	defer p.tellLongWait(writer, w.saves)()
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
		conn, err := w.from.served(ctx, conn, ok)
		return conn, w.from, err
	case <-ctx.Done():
		waited()
		p.mu.Lock()
		select {
		case conn, ok := <-w.ready:
			// Served as the caller gave up: pass it on.
			p.mu.Unlock()
			switch {
			case conn != nil:
				_ = w.from.put(conn, true)
			case ok:
				w.from.drop()
			}
		default:
			p.takeWaiter(entry)
			p.mu.Unlock()
		}
		return nil, nil, ctx.Err()
	}
}

const (
	// sqliteOpenLimit ends the opening of a connection that nobody waits for any more.
	sqliteOpenLimit = time.Minute
	// sqliteOpenEndLimit is how long close waits for openings that were told to end.
	sqliteOpenEndLimit = 5 * time.Second
)

// openingEnded is called when the connection opened for w is handed on or closed.
func (p *sqliteConns) openingEnded(w *connWaiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.opening, w)
	if p.opened != nil && len(p.opening) == 0 {
		close(p.opened)
		p.opened = nil
	}
}

// openBeside opens a connection for w, and returns that one or another that comes back before
// it is open. A new one reads the schema first, some hundred pages one after the other:
// seconds on a cold disk that others use, while a question takes milliseconds. The new
// one then serves whoever is next. It is called with p.mu held and the new one counted.
func (p *sqliteConns) openBeside(ctx context.Context, w *connWaiter, writer bool) (*sqliteConn, *sqliteConns, error) {
	w.opening = true
	entry := p.stand(w, writer)
	// One that nobody waits for any more goes behind those of the other pools that
	// somebody does: after a start a page opened a dozen here, and got its first answer
	// from one that came back, while its next question stood behind them all.
	first := firstInLine(ctx)
	p.beginOpening(w, entry, func() bool { return !w.served.Load() && first() })
	p.mu.Unlock()
	defer p.tellLongWait(writer, w.saves)()
	censusPoolOpen(ctx)
	if finish := trackQueryWait(ctx, poolAcquire); finish != nil {
		defer finish()
	}
	select {
	case conn, ok := <-w.ready:
		if !ok {
			p.mu.Lock()
			defer p.mu.Unlock()
			if w.err != nil {
				return nil, nil, w.err
			}
			return nil, nil, errSQLiteClosed
		}
		conn, err := w.from.served(ctx, conn, ok)
		return conn, w.from, err
	case <-ctx.Done():
		p.mu.Lock()
		if !w.out {
			p.takeWaiter(entry)
			p.mu.Unlock()
			return nil, nil, ctx.Err()
		}
		p.mu.Unlock()
		if conn := <-w.ready; conn != nil {
			_ = w.from.put(conn, true)
		}
		return nil, nil, ctx.Err()
	}
}

// beginOpening opens a connection for w, which stands in the line as entry, or for nobody
// yet if w is out of it. first says whether w is somebody who waits. It is called with
// p.mu held and the new connection counted.
func (p *sqliteConns) beginOpening(w *connWaiter, entry *list.Element, first func() bool) {
	openCtx, cancel := context.WithTimeout(withFirstInLine(context.Background(), func() bool { return first() || p.relying.Load() > 0 }), sqliteOpenLimit)
	if p.opening == nil {
		p.opening = map[*connWaiter]context.CancelFunc{}
	}
	p.opening[w] = cancel
	p.coming++
	go func() {
		defer p.openingEnded(w)
		conn, err := p.open(openCtx)
		cancel()
		if err != nil {
			p.mu.Lock()
			p.coming--
			if !w.out {
				p.takeWaiter(entry)
				w.err = err
				close(w.ready)
			}
			p.dropLocked()
			p.mu.Unlock()
			p.gate.kickReclaim()
			return
		}
		p.mu.Lock()
		if !w.out {
			p.coming--
			p.takeWaiter(entry).ready <- conn
			p.mu.Unlock()
			p.gate.kickReclaim() // While it opened it read the schema, see below.
			return
		}
		conn.coming = true // until put has it
		p.mu.Unlock()
		// While it opened it read the schema: a WAL that this held may be truncated now.
		_ = p.put(conn, true)
	}()
}

// sqliteAheadConns is how many connections are ready, or on their way, for whoever comes
// next while sqliteKeptConns or more are in use. A list or a count can keep one for
// minutes, and on a disk that is busy with them reading the schema takes longer than a
// player waits to report where it is.
const sqliteAheadConns = 2

// unclaimedLocked is how many connections are idle or being opened beyond those that
// somebody waits for already.
func (p *sqliteConns) unclaimedLocked() int {
	return len(p.idle) + p.coming - p.waiting.Len()
}

// openAheadLocked opens what sqliteAheadConns asks for. One that fails is tried again with
// the next checkout.
func (p *sqliteConns) openAheadLocked() {
	if p.closed || p.live-len(p.idle)-p.coming < sqliteKeptConns {
		return
	}
	for p.live < p.capacity && p.unclaimedLocked() < sqliteAheadConns {
		p.live++
		w := &connWaiter{ready: make(chan *sqliteConn, 1), opening: true, out: true}
		w.served.Store(true)
		p.beginOpening(w, nil, always(false))
	}
}

func (p *sqliteConns) served(ctx context.Context, conn *sqliteConn, ok bool) (*sqliteConn, error) {
	switch {
	case !ok:
		return nil, errSQLiteClosed
	case conn == nil:
		return p.openOne(ctx)
	}
	p.mu.Lock()
	p.openAheadLocked()
	p.mu.Unlock()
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
// connection gets leave to open one in that place, but not of those kept for saves: whoever
// waits for one stands in the pool's own line too, and refill opens it.
func (p *sqliteConns) drop() {
	p.mu.Lock()
	p.dropLocked()
	p.mu.Unlock()
}

func (p *sqliteConns) dropLocked() {
	p.live--
	if p.closed || p.root != nil || p.live >= p.capacity {
		return
	}
	for front := p.waiting.Front(); front != nil; front = front.Next() {
		if !front.Value.(*connWaiter).opening {
			p.live++
			p.takeWaiter(front).ready <- nil
			return
		}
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
	conn.reading.Store(nil)
	now := time.Now()
	p.mu.Lock()
	if conn.coming {
		conn.coming = false
		p.coming--
	}
	if !keep || p.closed || conn.mmapSuspended != p.suspendMmap.Load() {
		p.dropLocked()
		p.mu.Unlock()
		return conn.close()
	}
	if front := p.waiting.Front(); front != nil {
		p.takeWaiter(front).ready <- conn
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
	// A few stay: a page asks several questions at once, and each new
	// connection reads the schema before its first (KeepSQLiteReaders).
	for len(p.idle) > sqliteKeptConns && now.Sub(p.idle[0].idleSince) >= sqliteConnIdleTime {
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
	for _, p := range sqlitePoolOf(db).withSaves() {
		if p.suspendMmap.Swap(suspend) != suspend {
			p.closeIdle()
			p.refillSoon()
		}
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

// close ends the pool. Idle connections and those being opened are closed before
// it returns, because the caller may replace or delete the file next; one that is
// still in use is closed when its checkout is. The store's own work (beginOwn) and the
// handles that are being closed off the request path are over as well.
func (p *sqliteConns) close() error {
	defer p.gate.kickReclaim()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.end()
	var opened chan struct{}
	if len(p.opening) > 0 {
		opened = make(chan struct{})
		p.opened = opened
	}
	for _, stop := range p.opening {
		stop()
	}
	idle := p.idle
	p.idle = nil
	p.live -= len(idle)
	for front := p.waiting.Front(); front != nil; front = p.waiting.Front() {
		close(p.takeWaiter(front).ready)
	}
	p.mu.Unlock()
	var err error
	for _, saves := range p.withSaves()[1:] {
		err = errors.Join(err, saves.close())
	}
	for _, conn := range idle {
		err = errors.Join(err, conn.closeNative())
	}
	// A sync under way can't be ended and takes seconds on a slow disk. On Windows its
	// handle on the file would keep the caller from replacing it.
	p.own.Wait()
	limit := time.NewTimer(sqliteOpenEndLimit)
	defer limit.Stop()
	// An opening that was told to end hands its connection to those that are closed off
	// the request path. Ask for these only when no opening is left.
	openings := func() <-chan struct{} { return opened }
	for _, ended := range []func() <-chan struct{}{openings, retiredSQLiteConnectionsClosed} {
		if over := ended(); over != nil {
			select {
			case <-over:
			case <-limit.C:
				return err
			}
		}
	}
	return err
}

// beginOwn admits work of the store itself on a connection of the pool. The context ends
// when the pool is closed; done is called when the connection has been given back.
func (p *sqliteConns) beginOwn(ctx context.Context) (work context.Context, done func(), ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, false
	}
	p.own.Add(1)
	work, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.life, cancel)
	return work, func() { stop(); cancel(); p.own.Done() }, true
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
	over    chan struct{} // closed when it no longer runs
}

// retiredSQLiteConnectionsClosed returns a channel that is closed when all handles retired
// so far are closed, or nil when there are none.
func retiredSQLiteConnectionsClosed() <-chan struct{} {
	r := &sqliteRetired
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.running {
		return nil
	}
	return r.over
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
	if start {
		r.running, r.over = true, make(chan struct{})
	}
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
			close(r.over)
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
