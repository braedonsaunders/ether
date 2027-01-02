package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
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
	// What stands one behind the other until places are free again once PostgreSQL can be
	// reached, for everybody waits for that: a pause of the watch (pgWatchEvery), a call
	// that was made too soon and is made again (pgWatchCall), and a second look after it
	// has ended the processes (pgWatchEnded). Together 1.6 seconds, and three answers of
	// PostgreSQL. The watch's own old connection doesn't stand in that line: when it says
	// nothing for pgWatchCall, a new one is tried beside it (ask). Neither do pgx's 15
	// seconds: a place is with the watch after pgCleanEnd.
	pgWatchEvery = 500 * time.Millisecond
	pgWatchEnded = 100 * time.Millisecond
	pgWatchTry   = 8 * time.Second // for one question
	// pgWatchCall is how long the watch waits for its call to be taken. A call to a
	// machine that was away is repeated by the system less and less often; a new one
	// finds it sooner when it is back.
	pgWatchCall = time.Second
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
	net    *pgNet
	proc   pgProc
}

// pgProc is a process of PostgreSQL that belongs to one of our connections.
type pgProc struct {
	pid    uint32 // 0: it never got as far as having one
	began  string // when PostgreSQL started it; "": it was given up before that was asked
	pooled bool   // the number is a pooler's own
	// ago is how long before a question it was given up. Whoever has its number since then
	// began later.
	ago time.Duration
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
		l.places.watch.hold(l, pgProc{})
		return
	}
	l.free()
}

// closeConn ends the place of a connection that close has just closed.
func (l *pgPlace) closeConn(conn *stdlib.Conn) error {
	pg := conn.Conn().PgConn()
	behind, start := pg.IsClosed(), time.Now()
	l.proc.pid = pg.PID()
	err := conn.Close()
	ended := func() {
		// In good time: the server has stopped the query and ended the connection. When the
		// way there is broken it has heard nothing.
		if time.Since(start) < pgCleanEnd-time.Second && !l.net.isBroken() { // stdlib allows itself five seconds
			l.free()
		} else {
			l.places.watch.hold(l, l.proc)
		}
	}
	if !behind {
		ended()
		return err
	}
	select {
	case <-pg.CleanupDone():
		ended()
		return err
	default:
	}
	go func() {
		select {
		case <-pg.CleanupDone():
		case <-time.After(pgCleanEnd): // pgx still asks the server to stop; the watch does too
		}
		ended()
	}()
	return err
}

// pgWatch finds out when PostgreSQL has let go of connections whose end it didn't confirm:
// it asks which processes are there, and has it end those that are. After a network that
// swallowed everything PostgreSQL may not hear for a minute, or for hours, that nobody is
// at the other end. A server that is full lets no new connection in, so
// the one it asks on is opened with the store and kept. While it can't ask, the places
// stay taken. Behind a pooler such as PgBouncer the number of a process is the pooler's
// own; PostgreSQL doesn't know it, and the place is free after the time that pgx takes.
type pgWatch struct {
	log      *slog.Logger
	readMode *pgReadMode
	wake     chan struct{}
	stop     chan struct{}
	end      sync.Once
	// connect opens a connection to ask on; asks is run's own.
	connect func(context.Context) (pgAsker, error)
	asks    pgAsker
	lost    map[pgProc]bool // of the watch's own connections, given up as well

	mu      sync.Mutex
	held    map[*pgPlace]pgHeld
	running bool
	said    map[string]time.Time
}

type pgHeld struct {
	pgProc
	since time.Time
}

// pgAsker is a connection the watch asks on. end ends those of the processes that
// PostgreSQL still has, and returns them. close says which process is its own.
type pgAsker interface {
	end(context.Context, []pgProc) (map[uint32]bool, error)
	close() pgProc
}

func newPGWatch(cfg *pgx.ConnConfig, log *slog.Logger) *pgWatch {
	cfg = cfg.Copy()
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["application_name"] += "-places"
	dial := forPeople(cfg).DialFunc
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, pgWatchCall)
		defer cancel()
		return dial(ctx, network, addr)
	}
	if log == nil {
		log = slog.Default()
	}
	var few atomic.Bool
	return &pgWatch{log: log, readMode: &pgReadMode{log: log}, lost: map[pgProc]bool{}, said: map[string]time.Time{}, wake: make(chan struct{}, 1), stop: make(chan struct{}), held: map[*pgPlace]pgHeld{},
		connect: func(ctx context.Context) (pgAsker, error) {
			conn, err := pgx.ConnectConfig(ctx, cfg)
			if err != nil {
				return nil, err
			}
			proc, err := identify(ctx, conn, postgresSilence, &few)
			if err != nil {
				return nil, err
			}
			return pgAskConn{conn, proc}, nil
		}}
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

func (w *pgWatch) hold(l *pgPlace, proc pgProc) {
	select {
	case <-l.places.closed:
		l.free()
		return
	default:
	}
	w.mu.Lock()
	w.held[l] = pgHeld{pgProc: proc, since: time.Now()}
	w.mu.Unlock()
	w.start()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// release frees the held places that gone names, and those whose time is over. It returns
// what is left, and whether any of that never had a process number.
func (w *pgWatch) release(gone func(*pgPlace, pgHeld) bool) (left int, unnumbered bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for l, h := range w.held {
		over := time.Since(h.since) > pgHoldMost || h.pid == 0 && time.Since(h.since) > pgStartHold
		select {
		case <-l.places.closed:
			over = true
		default:
		}
		if over || gone(l, h) {
			delete(w.held, l)
			l.free()
			continue
		}
		unnumbered = unnumbered || h.pid == 0
	}
	return len(w.held), unnumbered
}

func (w *pgWatch) run() {
	none := func(*pgPlace, pgHeld) bool { return false }
	defer func() {
		if w.asks != nil {
			w.asks.close()
		}
	}()
	_, _, _ = w.ask()
	for {
		select {
		case <-w.stop:
			w.release(func(*pgPlace, pgHeld) bool { return true })
			return
		case <-w.wake:
		}
		every := pgWatchEvery
		for {
			select {
			case <-w.stop:
				w.release(func(*pgPlace, pgHeld) bool { return true })
				return
			case <-time.After(every):
			}
			left, _ := w.release(none)
			if left == 0 {
				break
			}
			unnumbered, ended := false, false
			if asked, alive, err := w.ask(); err == nil {
				// One that came meanwhile wasn't in the question: it isn't gone for that.
				left, unnumbered = w.release(func(l *pgPlace, h pgHeld) bool { return h.pid != 0 && asked[l] && !alive[h.pid] })
				ended = len(alive) > 0
			}
			if ended && every != pgWatchEnded {
				every = pgWatchEnded
			} else {
				every = pgWatchEvery // one that waits for its disk ends only after that
			}
			if unnumbered {
				// Where a new connection starts, those before it have started too, and ended:
				// nobody waits for them any more.
				if before, ok := w.starts(); ok {
					left, _ = w.release(func(_ *pgPlace, h pgHeld) bool { return h.pid == 0 && h.since.Before(before) })
				}
			}
			if left == 0 {
				break
			}
		}
	}
}

// ask returns which of the held processes PostgreSQL still has, and has it end them. When
// the connection kept for that says nothing for a while, new ones are tried beside it: it
// may be dead, and it may be the only one that a full server has room for.
// asked are the places that the question was about.
func (w *pgWatch) ask() (asked map[*pgPlace]bool, alive map[uint32]bool, err error) {
	w.mu.Lock()
	var procs []pgProc
	asked = map[*pgPlace]bool{}
	for l, h := range w.held {
		asked[l] = true
		if h.pid != 0 && !h.pooled {
			proc := h.pgProc
			proc.ago = time.Since(h.since)
			procs = append(procs, proc)
		}
	}
	for proc := range w.lost {
		procs = append(procs, proc)
	}
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), pgWatchTry)
	defer cancel()
	type answer struct {
		asks  pgAsker
		alive map[uint32]bool
		err   error
	}
	answers := make(chan answer, 2)
	try := func(asks pgAsker) {
		var a answer
		if a.asks = asks; asks == nil {
			for a.asks, a.err = w.connect(ctx); a.err != nil && ctx.Err() == nil; a.asks, a.err = w.connect(ctx) {
				var refused *pgconn.PgError
				if errors.As(a.err, &refused) {
					break
				}
				select {
				case <-time.After(pgWatchEnded):
				case <-ctx.Done():
				}
			}
		}
		if a.err == nil {
			a.alive, a.err = a.asks.end(ctx, procs)
		}
		answers <- a
	}
	left, kept := 1, w.asks
	go try(kept)
	beside := time.NewTimer(pgWatchCall)
	defer beside.Stop()
	if kept == nil {
		beside.Stop()
	}
	var last error
	for left > 0 {
		select {
		case a := <-answers:
			left--
			if a.err != nil {
				last = a.err
				if a.asks != nil {
					go w.leave(a.asks)
				}
				if a.asks == kept && kept != nil {
					w.asks = nil
					if beside.Stop() { // an idle one may have been cut meanwhile
						left++
						go try(nil)
					}
				}
				continue
			}
			if w.asks = a.asks; left > 0 {
				cancel()
				go func() { // the other one ends with ctx
					if b := <-answers; b.asks != nil {
						w.leave(b.asks)
					}
				}()
			}
			w.mu.Lock()
			for _, proc := range procs {
				if !a.alive[proc.pid] {
					delete(w.lost, proc)
				}
			}
			w.mu.Unlock()
			return asked, a.alive, nil
		case <-beside.C:
			left++
			go try(nil)
		}
	}
	return nil, nil, last
}

// leave gives up one of the watch's own connections. PostgreSQL may not hear of it either:
// it is ended with the next question.
func (w *pgWatch) leave(asks pgAsker) {
	if proc := asks.close(); proc.pid != 0 && proc.began != "" {
		w.mu.Lock()
		w.lost[proc] = true
		w.mu.Unlock()
	}
}

// starts reports whether the server starts a connection, and since when that was asked.
func (w *pgWatch) starts() (time.Time, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), pgWatchTry)
	defer cancel()
	asked := time.Now()
	conn, err := w.connect(ctx)
	if err != nil {
		return asked, false
	}
	conn.close()
	return asked, true
}

type pgAskConn struct {
	*pgx.Conn
	proc pgProc
}

func (c pgAskConn) close() pgProc {
	ctx, cancel := context.WithTimeout(context.Background(), pgCleanEnd)
	defer cancel()
	_ = c.Close(ctx)
	return c.proc
}

// A number is used again, by another server's process too. The one that is meant began when
// ours did, and that is asked in the statement that ends it. Of one that was given up before
// that was known, in the midst of its first exchange, it is asked whether the process is
// older than that moment and rests. Everybody may end processes of their own role.
func (c pgAskConn) end(ctx context.Context, procs []pgProc) (map[uint32]bool, error) {
	if len(procs) == 0 {
		return nil, c.Ping(ctx)
	}
	pids, began, ago := make([]int32, len(procs)), make([]string, len(procs)), make([]float64, len(procs))
	for i, p := range procs {
		pids[i], began[i], ago[i] = int32(p.pid), p.began, p.ago.Seconds()
	}
	rows, err := c.Query(ctx, `SELECT a.pid::bigint, CASE WHEN h.began<>'' OR a.usename=session_user AND a.state='idle'
			AND extract(epoch FROM clock_timestamp()-a.backend_start)>=h.ago THEN pg_terminate_backend(a.pid) ELSE false END
		FROM unnest($1::int[],$2::text[],$3::float8[]) h(pid,began,ago)
		JOIN pg_stat_activity a ON a.pid=h.pid AND (h.began='' OR a.usename=session_user AND extract(epoch FROM a.backend_start)::text=h.began)`, pids, began, ago)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	alive := map[uint32]bool{}
	for rows.Next() {
		var pid int64
		var ended bool
		if err := rows.Scan(&pid, &ended); err != nil {
			return nil, err
		}
		alive[uint32(pid)] = true
	}
	return alive, rows.Err()
}

// identify learns when PostgreSQL started the process of a new connection, and has it
// notice sooner that nobody is at the other end: it would keep the process for hours
// otherwise, with its place and its locks. Both in one round trip. Behind a pooler the
// number is the pooler's own: nothing is known then, and nothing set.
//
// silence is 0 for the pools of session locks. Whoever holds one isn't told that its
// connection has gone, so PostgreSQL keeps the lock until they give it back, and then the
// watch ends the process.
//
// tcp_user_timeout isn't among the settings: PostgreSQL would cut a client that rests in
// the middle of a large result. The watch ends what hangs on something unsent.
//
// Not every system PostgreSQL runs on has every setting, and one that is refused takes the
// statement with it. few remembers that, and goes on with those that all have.
func identify(ctx context.Context, conn *pgx.Conn, silence time.Duration, few *atomic.Bool) (proc pgProc, err error) {
	proc.pid = conn.PgConn().PID()
	third := strconv.Itoa(int((silence / 3).Seconds()))
	all := `('tcp_keepalives_idle','` + third + `'),('tcp_keepalives_interval','` + third + `'),('tcp_keepalives_count','2')`
	some := all + `,('client_connection_check_interval','5000')`
	for _, settings := range []string{some, all} {
		if settings == some && few.Load() {
			continue
		}
		var pid int64
		var set int
		err = conn.QueryRow(ctx, `SELECT pid::bigint, COALESCE(extract(epoch FROM backend_start)::text,''),
			(SELECT count(set_config(s.name,s.setting,false)) FROM (VALUES `+settings+`) s(name,setting) WHERE $2 AND pg_backend_pid()=$1)
			FROM pg_stat_activity WHERE pid=pg_backend_pid()`, pgx.QueryExecModeSimpleProtocol, int64(proc.pid), silence > 0).Scan(&pid, &proc.began, &set)
		var refused *pgconn.PgError
		switch {
		case err == nil:
			if proc.pooled = uint32(pid) != proc.pid; proc.pooled {
				proc.began = ""
			}
			return proc, nil
		case conn.IsClosed():
			return proc, err
		case errors.As(err, &refused) && settings == some:
			few.Store(true)
		default: // it works without knowing, as before
			return proc, nil
		}
	}
	return proc, nil
}

// pgNet is the network connection under one to PostgreSQL. It knows whether the way there
// broke: then the server hasn't heard that the connection ended.
type pgNet struct {
	net.Conn
	broken atomic.Bool
}

// takeTime lets both ends of a connection be silent for longer while it does work that
// nobody waits for and that would begin anew: the steps of an update and a restore, which
// run on the pool for requests. back undoes it.
func takeTime(ctx context.Context, conn *sql.Conn) (back func()) {
	set := func(ctx context.Context, silence time.Duration) {
		_ = conn.Raw(func(c any) error {
			pg, ok := c.(*pgConn)
			if !ok || pg.place == nil || pg.place.proc.began == "" || pg.place.net == nil {
				return nil
			}
			if tcp, ok := pg.place.net.Conn.(*net.TCPConn); ok {
				_ = tcp.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: silence / 3, Interval: silence / 3, Count: 2})
				if raw, err := tcp.SyscallConn(); err == nil {
					_ = raw.Control(func(fd uintptr) { _ = setUnsentTimeout(fd, unsentFor(silence)) })
				}
			}
			var few atomic.Bool
			_, err := identify(ctx, pg.PgxConn(), silence, &few)
			return err
		})
	}
	set(ctx, postgresWorkSilence)
	return func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgCleanEnd)
		defer cancel()
		set(ctx, postgresSilence)
	}
}

func (c *pgNet) isBroken() bool { return c != nil && c.broken.Load() }

func (c *pgNet) note(err error) {
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, os.ErrDeadlineExceeded) {
		c.broken.Store(true)
	}
}

func (c *pgNet) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.note(err)
	return n, err
}

func (c *pgNet) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.note(err)
	return n, err
}

type pgCallKey struct{}

// notePGCalls marks the attempt in ctx when a server takes a call of it.
func notePGCalls(dial pgconn.DialFunc) pgconn.DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		way := &pgNet{Conn: conn}
		if taken, ok := ctx.Value(pgCallKey{}).(*atomic.Pointer[pgNet]); ok {
			taken.Store(way)
		}
		return way, nil
	}
}

func pgRefused(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "53300"
}

// connect opens a connection, and waits for its turn when the server has no room for one
// more: other programs, or another Ether server, may be about to leave. Only one of a pool
// tries again at a time.
func (p *pgPlaces) connect(ctx context.Context, open func(context.Context) (*stdlib.Conn, *pgNet, error)) (*stdlib.Conn, *pgNet, error) {
	conn, way, err := open(ctx)
	if !pgRefused(err) {
		return conn, way, err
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
		return nil, way, err
	}
	defer func() { <-p.turn }()
	for pause := 100 * time.Millisecond; ; pause = min(2*pause, 2*time.Second) {
		select {
		case <-time.After(pause):
		case <-wait.Done():
			return nil, way, err
		}
		if conn, way, err = open(ctx); !pgRefused(err) {
			return conn, way, err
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
