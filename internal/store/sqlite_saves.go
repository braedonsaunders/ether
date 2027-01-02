package store

import (
	"context"
	"database/sql"
	"time"
)

// Connections for what people press.
//
// Lists and counts can keep every connection of the pool for minutes, and beside them, on
// a slow disk, a new one has to read the schema first: 45 s and more after a start, longer
// than a player waits to report that it stopped. The position was lost. So a few are open
// before anybody is let in, and only two get one: whoever has the writer's turn, and a
// request that says what somebody pressed (WithPressed).

const (
	// There is one writer at a time.
	sqliteWriterConns = 1
	// sqlitePressedConns serve what such requests read: who it is, which title, where they
	// were. They never take the writer's.
	sqlitePressedConns = 2
)

type savePools struct{ writer, pressed *sqliteConns }

// KeepForSaves opens the connections for saves of a SQLite database file, before the
// server listens. It waits for them as long as within; on a slower disk they come behind
// it, and until then a save uses the pool like others. Another database has none.
func KeepForSaves(ctx context.Context, db *sql.DB, within time.Duration) {
	if p := sqlitePoolOf(db); p != nil {
		p.keepForSaves(ctx, within)
	}
}

func (p *sqliteConns) keepForSaves(ctx context.Context, within time.Duration) {
	beside := func(count int) *sqliteConns {
		conns := newSQLiteConns(p.open, p.gate, count)
		conns.root, conns.mu = p, p.mu
		conns.suspendMmap.Store(p.suspendMmap.Load())
		return conns
	}
	saves := &savePools{writer: beside(sqliteWriterConns), pressed: beside(sqlitePressedConns)}
	p.mu.Lock()
	kept := !p.closed && p.saves.CompareAndSwap(nil, saves)
	p.mu.Unlock()
	if !kept {
		return
	}
	filled := make(chan struct{})
	go func() {
		defer close(filled)
		saves.writer.refill()
		saves.pressed.refill()
	}()
	limit := time.NewTimer(within)
	defer limit.Stop()
	select {
	case <-filled:
	case <-limit.C:
		storeLog().Info("store: the connections for saves open behind the start", "after", within)
	case <-ctx.Done():
	}
}

// withSaves is the pool and those beside it.
func (p *sqliteConns) withSaves() []*sqliteConns {
	if p == nil {
		return nil
	}
	if saves := p.saves.Load(); saves != nil {
		return []*sqliteConns{p, saves.pressed, saves.writer}
	}
	return []*sqliteConns{p}
}

// refillSoon opens anew what a pool for saves has lost, so that nobody who saves has to.
func (p *sqliteConns) refillSoon() {
	if p.root != nil {
		go p.refill()
	}
}

func (p *sqliteConns) refill() {
	ctx, done, ok := p.beginOwn(withFirstInLine(context.Background(), always(true)))
	if !ok {
		return
	}
	defer done()
	for {
		p.mu.Lock()
		if p.closed || p.live >= p.capacity {
			p.mu.Unlock()
			return
		}
		p.live++
		p.mu.Unlock()
		conn, err := p.open(ctx)
		if err != nil {
			p.drop()
			storeLog().Warn("store: open a connection for saves", "err", err)
			return
		}
		_ = p.put(conn, true)
	}
}

type pressedKey struct{}

// WithPressed marks a request that says what somebody pressed: stop, a mark, a rating, a
// setting. It holds until done is called, not for work that goes on behind the answer.
func WithPressed(ctx context.Context) (_ context.Context, done func()) {
	request, done := context.WithCancel(context.Background())
	return context.WithValue(ctx, pressedKey{}, request), done
}

func pressed(ctx context.Context) bool {
	request, ok := ctx.Value(pressedKey{}).(context.Context)
	return ok && request.Err() == nil
}

// takeForSave gives the writer and a request that saves their connection: one of those kept
// for them, an idle one of the pool, or the first of both that comes back. It returns nil
// for everybody else. The checkout belongs to the pool that it was taken from.
//
// Nobody waits only for the kept ones. Two requests that each read from one and ask another
// question would wait for each other, however many the pool has by then. In both lines a
// save waits for nothing that it wouldn't wait for without the kept ones.
func (c *stmtConn) takeForSave(ctx context.Context, writer bool) (*sqliteConn, error) {
	saves := c.pool.saves.Load()
	if saves == nil || !writer && !pressed(ctx) {
		return nil, nil
	}
	kept := saves.pressed
	if writer {
		kept = saves.writer
	}
	conn, from, err := c.pool.takeAlso(ctx, writer, kept)
	if err == nil {
		c.pool = from
	}
	return conn, err
}
