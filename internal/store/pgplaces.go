package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// A pool's limit counts what database/sql holds. PostgreSQL counts its own processes, and
// one lives on after its connection was given up: when a query runs out of time, pgx
// closes the connection behind its caller's back and asks the server to stop, which a
// server that waits for its disk doesn't do. Each round of time-outs then left a pool's
// worth of processes behind, until PostgreSQL refused every connection (53300).
//
// So each connection takes one of its pool's places before it is opened, and gives it
// back when PostgreSQL has let go of it.
type pgPlaces struct {
	slots  chan struct{}
	closed chan struct{}
	end    sync.Once
	watch  *pgWatch
	name   string // the pool's, for the log
	// turn is held by the one connection of this pool that is tried again while the
	// server is full. A play doesn't wait behind background work for it.
	turn chan struct{}
}

const (
	// pgCleanEnd is how long the end of a connection takes at most when the server
	// answers. Behind it pgx gives up after 15 seconds, and the process may live on.
	pgCleanEnd = 5 * time.Second
	// pgStartHold is how long PostgreSQL keeps a connection whose start was given up
	// (authentication_timeout).
	pgStartHold = time.Minute
	// pgHoldMost is when a place comes back whatever PostgreSQL says. None is ever lost.
	pgHoldMost = 10 * time.Minute
	// pgWatchEvery spaces the questions which processes are still there.
	pgWatchEvery = 2 * time.Second
	pgWatchTry   = 8 * time.Second
	// pgWatchCall is how long the watch waits for its call to be taken. A call to a
	// machine that was away is repeated by the system less and less often; a new one
	// finds it sooner when it is back, and requests wait for that.
	pgWatchCall = 2 * time.Second
	// pgRefusedMost is how long a connection without a deadline of its own is tried
	// again while the server refuses it.
	pgRefusedMost = 30 * time.Second
	pgWaitSaid    = 5 * time.Second
)

var errPGPoolClosed = errors.New("store: PostgreSQL pool is closed")

func newPGPlaces(n int, watch *pgWatch, name string) *pgPlaces {
	return &pgPlaces{name: name, turn: make(chan struct{}, 1), slots: make(chan struct{}, n), closed: make(chan struct{}), watch: watch}
}

func (p *pgPlaces) close() { p.end.Do(func() { close(p.closed) }) }

// take waits for a place, as long as ctx allows. The place belongs to the connection that
// is opened with it, not to the request that asked: database/sql may hand that connection
// to another one.
func (p *pgPlaces) take(ctx context.Context) (*pgPlace, error) {
	place := &pgPlace{places: p}
	select {
	case p.slots <- struct{}{}:
		return place, nil
	default:
	}
	start := time.Now()
	defer func() {
		if rec := recorderFrom(ctx); rec != nil {
			rec.waited(time.Since(start))
		}
	}()
	said := time.NewTimer(pgWaitSaid)
	defer said.Stop()
	for {
		select {
		case p.slots <- struct{}{}:
			return place, nil
		case <-p.closed:
			return nil, errPGPoolClosed
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-said.C:
			p.watch.say("PostgreSQL connections that were given up are still open; new ones wait", "pool", p.name, "size", cap(p.slots))
		}
	}
}

// pgPlace is one connection's place. It is given back once, however the connection ends.
type pgPlace struct {
	places *pgPlaces
	once   sync.Once
}

func (l *pgPlace) free() { l.once.Do(func() { <-l.places.slots }) }

// failed ends a place whose connection was never opened. When the attempt ran out of time
// the server may still be starting a process for it, but not when nobody took the call: a
// machine that is off or out of reach would otherwise fill every place with nothing.
//
// The error can't tell: pgx replaces it when the time is up, and joins those of several
// addresses.
func (l *pgPlace) failed(ctx context.Context, reached bool, err error) {
	var answer *pgconn.PgError
	if reached && !errors.As(err, &answer) && (ctx.Err() != nil || pgconn.Timeout(err) || errors.Is(err, context.DeadlineExceeded)) {
		l.places.watch.hold(l, 0)
		return
	}
	l.free()
}

// closeConn ends the place of a connection that close has just closed.
func (l *pgPlace) closeConn(conn *stdlib.Conn) error {
	pg := conn.Conn().PgConn()
	pid, behind, start := pg.PID(), pg.IsClosed(), time.Now()
	err := conn.Close()
	if !behind {
		if time.Since(start) < pgCleanEnd-time.Second { // stdlib allows itself five seconds
			l.free()
		} else {
			l.places.watch.hold(l, pid)
		}
		return err
	}
	select {
	case <-pg.CleanupDone():
		l.free()
		return err
	default:
	}
	go func() {
		select {
		case <-pg.CleanupDone():
			// In good time: the server has stopped the query and ended the connection.
			if time.Since(start) < pgCleanEnd {
				l.free()
				return
			}
		case <-time.After(pgHoldMost):
		}
		l.places.watch.hold(l, pid)
	}()
	return err
}

// pgWatch finds out when PostgreSQL has let go of connections whose end it didn't confirm:
// it asks which processes are there. A server that is full lets no new connection in, so
// the one it asks on is opened with the store and kept. While it can't ask, the places
// stay taken. Behind a pooler such as PgBouncer the number of a process is the pooler's
// own; PostgreSQL doesn't know it, and the place is free after the time that pgx takes.
type pgWatch struct {
	cfg  *pgx.ConnConfig
	log  *slog.Logger
	wake chan struct{}
	stop chan struct{}
	end  sync.Once
	conn *pgx.Conn // run's own

	mu      sync.Mutex
	held    map[*pgPlace]pgHeld
	running bool
	said    map[string]time.Time
}

type pgHeld struct {
	pid   uint32 // 0: it never got as far as having one
	since time.Time
}

func newPGWatch(cfg *pgx.ConnConfig, log *slog.Logger) *pgWatch {
	cfg = cfg.Copy()
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["application_name"] += "-places"
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, pgWatchCall)
		defer cancel()
		return dial(ctx, network, addr)
	}
	if log == nil {
		log = slog.Default()
	}
	return &pgWatch{cfg: cfg, log: log, said: map[string]time.Time{}, wake: make(chan struct{}, 1), stop: make(chan struct{}), held: map[*pgPlace]pgHeld{}}
}

func (w *pgWatch) close() { w.end.Do(func() { close(w.stop) }) }

// start opens the connection to ask on, before it is needed.
func (w *pgWatch) start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.running {
		w.running = true
		go w.run()
	}
}

// say logs each message once a minute.
func (w *pgWatch) say(msg string, args ...any) {
	w.mu.Lock()
	last, before := w.said[msg]
	quiet := before && time.Since(last) < time.Minute
	if !quiet {
		w.said[msg] = time.Now()
	}
	w.mu.Unlock()
	if !quiet {
		w.log.Warn("store: "+msg, args...)
	}
}

func (w *pgWatch) hold(l *pgPlace, pid uint32) {
	select {
	case <-l.places.closed:
		l.free()
		return
	default:
	}
	w.mu.Lock()
	w.held[l] = pgHeld{pid: pid, since: time.Now()}
	w.mu.Unlock()
	w.start()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// release frees the held places that gone names, and those whose time is over. It returns
// what is left, and whether any of that never had a process number.
func (w *pgWatch) release(gone func(pgHeld) bool) (left int, unnumbered bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for l, h := range w.held {
		over := time.Since(h.since) > pgHoldMost || h.pid == 0 && time.Since(h.since) > pgStartHold
		select {
		case <-l.places.closed:
			over = true
		default:
		}
		if over || gone(h) {
			delete(w.held, l)
			l.free()
			continue
		}
		unnumbered = unnumbered || h.pid == 0
	}
	return len(w.held), unnumbered
}

func (w *pgWatch) run() {
	none := func(pgHeld) bool { return false }
	defer w.drop()
	_, _ = w.ask()
	for {
		select {
		case <-w.stop:
			w.release(func(pgHeld) bool { return true })
			return
		case <-w.wake:
		}
		for {
			select {
			case <-w.stop:
				w.release(func(pgHeld) bool { return true })
				return
			case <-time.After(pgWatchEvery):
			}
			left, _ := w.release(none)
			if left == 0 {
				break
			}
			unnumbered := false
			if alive, err := w.ask(); err == nil {
				left, unnumbered = w.release(func(h pgHeld) bool { return h.pid != 0 && !alive[h.pid] })
			}
			if unnumbered {
				// Where a new connection starts, those before it have started too, and ended:
				// nobody waits for them any more.
				if before, ok := w.starts(); ok {
					left, _ = w.release(func(h pgHeld) bool { return h.pid == 0 && h.since.Before(before) })
				}
			}
			if left == 0 {
				break
			}
		}
	}
}

// ask returns the processes PostgreSQL has now. A connection that failed is replaced only
// when it is really gone, so there is never a second one beside it for long.
func (w *pgWatch) ask() (map[uint32]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgWatchTry)
	defer cancel()
	for again := w.conn != nil; ; again = false { // an idle one may have been cut meanwhile
		if w.conn == nil {
			conn, err := pgx.ConnectConfig(ctx, w.cfg)
			if err != nil {
				return nil, err
			}
			w.conn = conn
		}
		alive, err := pgBackends(ctx, w.conn)
		if err == nil {
			return alive, nil
		}
		w.drop()
		if !again || ctx.Err() != nil {
			return nil, err
		}
	}
}

func (w *pgWatch) drop() {
	if w.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pgCleanEnd)
	defer cancel()
	done := w.conn.PgConn().CleanupDone()
	_ = w.conn.Close(ctx)
	<-done // pgx takes 15 seconds at most
	w.conn = nil
}

// starts reports whether the server starts a connection, and since when that was asked.
func (w *pgWatch) starts() (time.Time, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), pgWatchTry)
	defer cancel()
	asked := time.Now()
	conn, err := pgx.ConnectConfig(ctx, w.cfg)
	if err != nil {
		return asked, false
	}
	_ = conn.Close(ctx)
	return asked, true
}

// pgBackends lists PostgreSQL's processes. The function needs no privilege for that.
func pgBackends(ctx context.Context, conn *pgx.Conn) (map[uint32]bool, error) {
	rows, err := conn.Query(ctx, `SELECT pid::bigint FROM pg_stat_get_activity(NULL)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	alive := map[uint32]bool{}
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err != nil {
			return nil, err
		}
		alive[uint32(pid)] = true
	}
	return alive, rows.Err()
}

type pgCallKey struct{}

// notePGCalls marks the attempt in ctx when a server takes a call of it.
func notePGCalls(dial pgconn.DialFunc) pgconn.DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err == nil {
			if taken, ok := ctx.Value(pgCallKey{}).(*atomic.Bool); ok {
				taken.Store(true)
			}
		}
		return conn, err
	}
}

func pgRefused(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "53300"
}

// connect opens a connection, and waits for its turn when the server has no room for one
// more: other programs, or another Ether server, may be about to leave. Only one of a pool
// tries again at a time.
func (p *pgPlaces) connect(ctx context.Context, open func(context.Context) (*stdlib.Conn, bool, error)) (*stdlib.Conn, bool, error) {
	conn, reached, err := open(ctx)
	if !pgRefused(err) {
		return conn, reached, err
	}
	p.watch.say("PostgreSQL has no room for another connection (max_connections); trying again", "pool", p.name, "error", err)
	wait := ctx
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, pgRefusedMost)
		defer cancel()
	}
	select {
	case p.turn <- struct{}{}:
	case <-wait.Done():
		return nil, true, err
	}
	defer func() { <-p.turn }()
	for pause := 100 * time.Millisecond; ; pause = min(2*pause, 2*time.Second) {
		select {
		case <-time.After(pause):
		case <-wait.Done():
			return nil, true, err
		}
		if conn, reached, err = open(ctx); !pgRefused(err) {
			return conn, reached, err
		}
	}
}

// PostgresServerConnections is about the most that one Ether server has in PostgreSQL: its
// pools (12 general, 4 catalogue, 4 background, 4 session-lock, 1 worker-lock), and one each
// for the watch of places, the monitor, the cluster's leadership and its messages. In
// trouble the monitor's own watch and a trial start come on top for moments.
const PostgresServerConnections = 16 + 4 + 4 + 1 + 5

// PostgresRoom is how many connections PostgreSQL lets ordinary users have together.
func PostgresRoom(ctx context.Context, db *sql.DB) (int, error) {
	var room int
	err := db.QueryRowContext(ctx, `SELECT SUM(CASE WHEN name='max_connections' THEN setting::int ELSE -setting::int END)
		FROM pg_settings WHERE name IN ('max_connections','superuser_reserved_connections','reserved_connections')`).Scan(&room)
	return room, err
}
