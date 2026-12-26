package store

import (
	"context"
	"database/sql/driver"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// Reading a changed schema, one connection after the other.
//
// A connection that finds the schema changed reads all of it again: 2,700 objects and
// 14,000 lines of statistics, 94 ms. All connections find it at the same moment, and each
// of the hundreds of thousands of small allocations takes the driver's one lock. Four at
// once need 0.7 s each and sixteen 4 s, whatever the number of processors, while sixteen
// in turn are through after 2.4 s and the first of them after 0.1 s.
//
// So they queue, whoever answers a person first (firstInLine). Whoever reads holds its
// connection and nothing else: no lock of the pool, and the writer's turn only where the
// writer itself has to read. After a commit that changed the schema a few idle connections
// read it on the side (freshenIdle), and a checkout takes one of those (sqliteConns.pick).

// schemaLineLimit is how long a connection stands in the line. After that it reads beside
// the others: one that hangs must not stop them all.
const schemaLineLimit = 5 * time.Second

// schemaFreshIdle is how many idle connections are kept up to date. A page asks a few
// questions at once.
const schemaFreshIdle = 4

type schemaLine struct {
	mu    sync.Mutex
	taken bool
	// waiting holds those who answer a person, and the others.
	waiting [2][]chan struct{}
}

// enter waits for the turn. leave must be called, also after the limit.
func (l *schemaLine) enter(ctx context.Context, first bool) (leave func(), err error) {
	l.mu.Lock()
	if !l.taken {
		l.taken = true
		l.mu.Unlock()
		return l.leave, nil
	}
	line := &l.waiting[1]
	if first {
		line = &l.waiting[0]
	}
	turn := make(chan struct{})
	*line = append(*line, turn)
	l.mu.Unlock()
	limit := time.NewTimer(schemaLineLimit)
	defer limit.Stop()
	select {
	case <-turn:
		return l.leave, nil
	case <-limit.C:
	case <-ctx.Done():
		err = ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.Index(*line, turn); i >= 0 {
		*line = slices.Delete(*line, i, i+1)
		return func() {}, err
	}
	// The turn came at the same moment.
	if err != nil {
		l.nextLocked()
		return func() {}, err
	}
	return l.leave, nil
}

func (l *schemaLine) leave() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextLocked()
}

func (l *schemaLine) nextLocked() {
	for i := range l.waiting {
		if len(l.waiting[i]) > 0 {
			close(l.waiting[i][0])
			l.waiting[i] = slices.Delete(l.waiting[i], 0, 1)
			return
		}
	}
	l.taken = false
}

type firstInLineKey struct{}

// withFirstInLine is for a context that has lost what firstInLine looks for.
func withFirstInLine(ctx context.Context, first bool) context.Context {
	return context.WithValue(ctx, firstInLineKey{}, first)
}

// firstInLine reports whether ctx belongs to a request of an app, whose origin the
// dispatcher names, or to whoever has the writer's turn, which everybody waits for. Loops
// have a name of their own; what has none may be a film that somebody watches.
func firstInLine(ctx context.Context) bool {
	if first, ok := ctx.Value(firstInLineKey{}).(bool); ok {
		return first
	}
	origin := perftrace.Origin(ctx)
	return origin == "" || strings.HasPrefix(origin, "http ")
}

// schemaRead reports whether the connection has read the schema since it last changed.
func (c *sqliteConn) schemaRead() bool {
	return c.gate == nil || c.schemaSeen == c.gate.schemaCount.Load()
}

// readSchema has the connection read the schema in its turn, and with setup prepares its
// session from it. A question that fails is no error here: the caller's own will say.
func (c *sqliteConn) readSchema(ctx context.Context, setup bool) error {
	leave, err := c.gate.schema.enter(ctx, firstInLine(ctx))
	if err != nil {
		return err
	}
	defer leave()
	c.uncounted(func() {
		c.lookAtSchema(ctx)
		if setup {
			c.setupSession(ctx)
		}
	})
	return nil
}

// maySchema reports whether query can change the schema: its first word does, it holds
// more than one statement, or it sets SQLite's number itself, as a table swap does.
func maySchema(query string) bool {
	query = strings.TrimSpace(query)
	for _, verb := range []string{"CREATE", "DROP", "ALTER", "--", "/*"} {
		if len(query) > len(verb) && strings.EqualFold(query[:len(verb)], verb) {
			return true
		}
	}
	return strings.Contains(query, ";") || strings.Contains(query, "schema_version=")
}

// changedSchema is called before a commit, or after a statement outside a transaction. If
// a statement since the last call changed the schema, it tells the other connections and
// keeps the turn to read it until done is called: before the commit they would read the
// old one, and beside it all at once. This connection has read it.
func (c *stmtConn) changedSchema(ctx context.Context) (done func()) {
	conn := c.sqliteConn
	if conn == nil || conn.gate == nil || !conn.maySchema {
		return func() {}
	}
	conn.maySchema = false
	ctx = context.WithoutCancel(ctx)
	version, ok := conn.schemaVersion(ctx)
	if ok && conn.gate.schemaVersion.Swap(version) == version {
		return func() {}
	}
	leave, _ := conn.gate.schema.enter(ctx, true)
	conn.schemaSeen = conn.gate.schemaCount.Add(1)
	return leave
}

// lookAtSchema asks the smallest question that has SQLite read a changed schema.
func (c *sqliteConn) lookAtSchema(ctx context.Context) {
	queryer, ok := c.inner.(driver.QueryerContext)
	if c.gate == nil || !ok {
		return
	}
	seen := c.gate.schemaCount.Load()
	rows, err := queryer.QueryContext(ctx, "SELECT 1 FROM main.sqlite_schema LIMIT 1", nil)
	if err != nil {
		return
	}
	defer rows.Close()
	if err := rows.Next(make([]driver.Value, 1)); err == nil || err == io.EOF {
		c.schemaSeen = seen
	}
}

// pick chooses an idle connection: the one used last that has read the present schema. A
// writer rather takes one that also has the current capture of an online move, so that it
// installs none in its turn (online_move_capture.go).
func (p *sqliteConns) pick(writer bool) int {
	capture := p.gate.currentCapture()
	best, score := len(p.idle)-1, -1
	for i, conn := range slices.Backward(p.idle) {
		s := 0
		if conn.schemaRead() {
			s++
		}
		if writer && conn.capture == capture {
			s += 2
		}
		if s > score {
			best, score = i, s
		}
	}
	return best
}

// kickSchema has a goroutine bring a few idle connections up to date with the schema,
// unless one is at it already.
func (g *writeGate) kickSchema() {
	g.schemaAgain.Store(true)
	if !g.schemaFreshening.CompareAndSwap(false, true) {
		return
	}
	go func() {
		for {
			for g.schemaAgain.Swap(false) {
				sqlitePools.Range(func(_, v any) bool {
					if p := v.(*sqliteConns); p.gate == g {
						p.freshenIdle()
					}
					return true
				})
			}
			g.schemaFreshening.Store(false)
			// A kick just before the store above left its work to this goroutine.
			if !g.schemaAgain.Load() || !g.schemaFreshening.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

// freshenIdle takes idle connections out one at a time, has each read the schema and gives
// it back, until enough have.
func (p *sqliteConns) freshenIdle() {
	ctx, done, ok := p.beginOwn(withFirstInLine(context.Background(), false))
	if !ok {
		return
	}
	defer done()
	for ctx.Err() == nil {
		p.mu.Lock()
		fresh, stale := 0, -1
		for i, conn := range p.idle {
			if conn.schemaRead() {
				fresh++
			} else {
				stale = i
			}
		}
		if stale < 0 || fresh >= schemaFreshIdle {
			p.mu.Unlock()
			return
		}
		conn := p.idle[stale]
		p.idle = slices.Delete(p.idle, stale, stale+1)
		p.mu.Unlock()
		conn.closeLate()
		err := conn.resetSession(ctx)
		// It read, so it may have kept the write-ahead log from being truncated.
		_ = p.put(conn, err == nil && conn.schemaRead())
	}
}
