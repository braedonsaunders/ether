package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// haltingProxy stands before PostgreSQL. While it halts, the server learns neither that a
// query is to stop nor that its client has gone, as when it waits for its disk.
type haltingProxy struct {
	ln     net.Listener
	server string
	halt   atomic.Pointer[chan struct{}]
}

func newHaltingProxy(t *testing.T, server string) *haltingProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &haltingProxy{ln: ln, server: server}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(client)
		}
	}()
	return p
}

func (p *haltingProxy) stop() (resume func()) {
	halt := make(chan struct{})
	p.halt.Store(&halt)
	return func() { p.halt.Store(nil); close(halt) }
}

func (p *haltingProxy) wait() {
	if halt := p.halt.Load(); halt != nil {
		<-*halt
	}
}

func (p *haltingProxy) serve(client net.Conn) {
	defer client.Close()
	head := make([]byte, 8)
	if _, err := io.ReadFull(client, head); err != nil {
		return
	}
	if binary.BigEndian.Uint32(head[4:]) == 80877102 { // a cancel request
		p.wait()
	}
	server, err := net.Dial("tcp", p.server)
	if err != nil {
		return
	}
	defer server.Close()
	if _, err := server.Write(head); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(client, server)
		_ = client.Close()
	}()
	_, _ = io.Copy(server, client)
	p.wait()
}

// placesURL is the test server's URL through addr, in a schema that has all steps.
func placesURL(t *testing.T, addr, application string) (string, *pgx.ConnConfig) {
	t.Helper()
	base := pgURL(t)
	var schema string
	if err := OpenTest(t).QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	if addr != "" {
		u.Host = addr
	}
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("application_name", application)
	u.RawQuery = q.Encode()
	cfg, err := parsePostgresConfig(u.String())
	if err != nil {
		t.Fatal(err)
	}
	return u.String(), cfg
}

// Two servers ask a PostgreSQL that hangs, and give up every second. The connections that
// live there never exceed the limits of their pools, and both work again right after.
func TestAHangingPostgresIsNotFilledWithConnections(t *testing.T) {
	const application, lock = "places-halt", 7_310_023
	direct, err := parsePostgresConfig(pgURL(t))
	if err != nil {
		t.Fatal(err)
	}
	if direct.TLSConfig != nil {
		t.Skip("the proxy needs a plain connection")
	}
	proxy := newHaltingProxy(t, net.JoinHostPort(direct.Host, fmt.Sprint(direct.Port)))
	through, _ := placesURL(t, proxy.ln.Addr().String(), application)
	admin, err := pgx.ConnectConfig(t.Context(), direct)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	if _, err := admin.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, lock); err != nil {
		t.Fatal(err)
	}
	var servers [2]*sql.DB
	for i := range servers {
		if servers[i], _, err = OpenWith(t.Context(), Options{URL: through}); err != nil {
			t.Fatal(err)
		}
		defer servers[i].Close()
	}
	monitor, err := OpenPostgresMonitor(through)
	if err != nil {
		t.Fatal(err)
	}
	defer monitor.Close()

	resume := proxy.stop()
	load, stop := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	for _, db := range servers {
		for _, pool := range []*sql.DB{db, CatalogueReader(WithCatalogueRead(context.Background()), db), BackgroundDB(db)} {
			for range 16 {
				workers.Go(func() {
					for load.Err() == nil {
						ctx, cancel := context.WithTimeout(load, time.Second)
						_, _ = pool.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?)`, lock)
						cancel()
					}
				})
			}
		}
	}
	// Each server's pools, with the connection that asks for them and one that tries
	// whether new ones start.
	const most = 2 * (25 + 2)
	highest := 0
	// Longer than the 15 seconds after which pgx no longer waits for a server.
	for end := time.Now().Add(25 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		var n int
		if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE $1||'%'`, application).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if highest = max(highest, n); highest > most {
			break
		}
	}
	stop()
	workers.Wait()
	if _, err := admin.Exec(t.Context(), `SELECT pg_advisory_unlock($1)`, lock); err != nil {
		t.Fatal(err)
	}
	resumed := time.Now()
	resume()
	if highest > most {
		t.Fatalf("%d connections, want %d at most", highest, most)
	}
	for i, db := range servers {
		for name, pool := range map[string]*sql.DB{"requests": db, "catalogue": CatalogueReader(WithCatalogueRead(context.Background()), db)} {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			_, err := pool.ExecContext(ctx, `SELECT 1`)
			cancel()
			if err != nil {
				t.Fatalf("server %d, %s, after the halt: %v", i, name, err)
			}
		}
	}
	t.Logf("%d connections at most, both servers work again after %s", highest, time.Since(resumed).Round(time.Millisecond))
}

// swallowingProxy is a network that takes everything for a while and says nothing. What was
// open then stays open at the server's end, and nothing comes through it any more.
type swallowingProxy struct {
	ln   net.Listener
	away atomic.Bool
	end  chan struct{}
}

func newSwallowingProxy(t *testing.T, server string) *swallowingProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &swallowingProxy{ln: ln, end: make(chan struct{})}
	t.Cleanup(func() { close(p.end); _ = ln.Close() })
	pass := func(to, from net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := from.Read(buf)
			if p.away.Load() {
				<-p.end
			}
			if err != nil {
				_ = to.Close()
				return
			}
			if _, err := to.Write(buf[:n]); err != nil {
				_ = from.Close()
				return
			}
		}
	}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				if p.away.Load() {
					<-p.end
					_ = client.Close()
					return
				}
				conn, err := net.Dial("tcp", server)
				if err != nil {
					_ = client.Close()
					return
				}
				go pass(conn, client)
				pass(client, conn)
			}()
		}
	}()
	return p
}

// The network between Ether and PostgreSQL swallows everything three times, and
// PostgreSQL never hears that the connections of before were given up. Ether ends them
// itself once it reaches PostgreSQL again: they would hold all places for hours.
func TestPlacesComeBackAfterANetworkThatSwallowedEverything(t *testing.T) {
	const application = "places-swallowed"
	direct, err := parsePostgresConfig(pgURL(t))
	if err != nil {
		t.Fatal(err)
	}
	if direct.TLSConfig != nil {
		t.Skip("the proxy needs a plain connection")
	}
	proxy := newSwallowingProxy(t, net.JoinHostPort(direct.Host, fmt.Sprint(direct.Port)))
	through, _ := placesURL(t, proxy.ln.Addr().String(), application)
	db, _, err := OpenWith(t.Context(), Options{URL: through})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pools := map[string]*sql.DB{"requests": db, "catalogue": CatalogueReader(WithCatalogueRead(context.Background()), db), "background": BackgroundDB(db)}
	load, stop := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	for _, pool := range pools {
		for range 16 {
			workers.Go(func() {
				for load.Err() == nil {
					ctx, cancel := context.WithTimeout(load, time.Second)
					_, _ = pool.ExecContext(ctx, `SELECT pg_sleep(0.05)`)
					cancel()
				}
			})
		}
	}
	// The monitor decides whether requests are let in at all. It has one place, and asks
	// for it every second. Its watch isn't started before the first connection is lost.
	monitor, err := OpenPostgresMonitor(through)
	if err != nil {
		t.Fatal(err)
	}
	defer monitor.Close()
	var heard atomic.Int64
	workers.Go(func() {
		for load.Err() == nil {
			ctx, cancel := context.WithTimeout(load, time.Second)
			if monitor.PingContext(ctx) == nil {
				heard.Store(time.Now().UnixNano())
			}
			cancel()
			select {
			case <-load.Done():
			case <-time.After(time.Second):
			}
		}
	})
	const key = "places-swallowed"
	unlock, held, err := TrySessionLock(t.Context(), db, key)
	if err != nil || !held {
		t.Fatalf("lock: %t, %v", held, err)
	}
	time.Sleep(2 * time.Second)
	for range 2 {
		proxy.away.Store(true)
		time.Sleep(12 * time.Second)
		proxy.away.Store(false)
		time.Sleep(5 * time.Second)
	}
	proxy.away.Store(true)
	time.Sleep(30 * time.Second)
	proxy.away.Store(false)
	back := time.Now()
	for name, pool := range pools {
		// Without that none comes back within ten minutes.
		for {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			_, err := pool.ExecContext(ctx, `SELECT 1`)
			cancel()
			if err == nil {
				t.Logf("%s: %s after the network was back", name, time.Since(back).Round(10*time.Millisecond))
				break
			}
			if time.Since(back) > 3*time.Minute {
				t.Fatalf("%s: no place after %s: %v", name, time.Since(back).Round(time.Second), err)
			}
		}
	}
	for heard.Load() < back.UnixNano() {
		if time.Since(back) > 3*time.Minute {
			t.Fatal("the monitor hears nothing")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("the monitor: %s", time.Unix(0, heard.Load()).Sub(back).Round(10*time.Millisecond))
	// Whoever held a lock through it gives it back, and it is free: its process is ended.
	unlock()
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		again, held, err := TrySessionLock(ctx, db, key)
		cancel()
		if err == nil && held {
			again()
			break
		}
		if time.Since(back) > 3*time.Minute {
			t.Fatalf("the lock isn't free: %t, %v", held, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("the lock: %s", time.Since(back).Round(10*time.Millisecond))
	stop()
	workers.Wait()
	// Nothing of before is left at the server's end.
	admin, err := pgx.ConnectConfig(t.Context(), direct)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	for end := time.Now().Add(3 * time.Minute); ; time.Sleep(100 * time.Millisecond) {
		var n, watching int
		if err := admin.QueryRow(t.Context(), `SELECT count(*),count(*) FILTER (WHERE application_name LIKE '%-places') FROM pg_stat_activity WHERE application_name LIKE $1||'%'`, application).Scan(&n, &watching); err != nil {
			t.Fatal(err)
		}
		if n <= 25+1 && watching <= 1 {
			t.Logf("%d connections, %d of the watch", n, watching)
			break
		} else if time.Now().After(end) {
			t.Fatalf("%d connections are left, %d of the watch", n, watching)
		}
	}
}

// Another process can have the number of one that was given up. It isn't ended.
func TestOnlyWhatWasGivenUpIsEnded(t *testing.T) {
	_, cfg := placesURL(t, "", "places-ended")
	ask, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ask.Close(context.Background())
	other, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(context.Background())
	var few atomic.Bool
	proc, err := identify(t.Context(), other, postgresSilence, &few)
	if err != nil || proc.began == "" || proc.pooled {
		t.Fatalf("process %+v, %v", proc, err)
	}
	var idle, looks string
	if err := other.QueryRow(t.Context(), `SELECT current_setting('tcp_keepalives_idle'),current_setting('client_connection_check_interval')`).Scan(&idle, &looks); err != nil {
		t.Fatal(err)
	}
	t.Logf("PostgreSQL asks after a silent client every %s s, looks every %s; fewer settings: %t", idle, looks, few.Load()) // 0 over a local socket
	pid := other.PgConn().PID()
	asks := pgAskConn{Conn: ask}
	if alive, err := asks.end(t.Context(), []pgProc{{pid: pid, began: "1.5"}}); err != nil || len(alive) != 0 {
		t.Fatalf("one that began at another time: %v, %v", alive, err)
	}
	if err := other.Ping(t.Context()); err != nil {
		t.Fatalf("it was ended: %v", err)
	}
	// The one of which only the number is known was given up long before this one began.
	if alive, err := asks.end(t.Context(), []pgProc{{pid: pid, ago: time.Hour}}); err != nil || !alive[pid] {
		t.Fatalf("one of which only the number is known: %v, %v", alive, err)
	}
	if err := other.Ping(t.Context()); err != nil {
		t.Fatalf("it was ended by its number alone: %v", err)
	}
	if alive, err := asks.end(t.Context(), []pgProc{proc}); err != nil || !alive[pid] {
		t.Fatalf("one that was given up: %v, %v", alive, err)
	}
	if err := other.Ping(t.Context()); err == nil {
		t.Fatal("it is still there")
	}

	// The network goes in the midst of the first exchange: nobody knows when it began.
	third, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close(context.Background())
	given := time.Now()
	for number := third.PgConn().PID(); ; time.Sleep(10 * time.Millisecond) {
		alive, err := asks.end(t.Context(), []pgProc{{pid: number, ago: time.Since(given)}})
		if err != nil {
			t.Fatal(err)
		}
		if !alive[number] {
			break
		}
	}
	if err := third.Ping(t.Context()); err == nil {
		t.Fatal("one that was given up in its first exchange is still there")
	}
}

// A statement that says nothing for longer than a dead line may be silent goes on, in every
// pool: the machine at the other end still answers.
func TestALongSilentStatementGoesOn(t *testing.T) {
	db := OpenTest(t)
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL only")
	}
	through, _ := placesURL(t, "", "places-long")
	db, _, err := OpenWith(t.Context(), Options{URL: through})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seconds := (postgresSilence + 5*time.Second).Seconds()
	if long, err := strconv.ParseFloat(os.Getenv("ETHER_TEST_LONG_STATEMENT"), 64); err == nil {
		seconds = long
	}
	var pools sync.WaitGroup
	for name, pool := range map[string]*sql.DB{"requests": db, "background": BackgroundDB(db)} {
		pools.Go(func() {
			start := time.Now()
			if _, err := pool.ExecContext(t.Context(), `SELECT pg_sleep(?)`, seconds); err != nil {
				t.Errorf("%s: a statement of %.0f s ended after %s: %v", name, seconds, time.Since(start), err)
			}
		})
	}
	pause := time.Duration(seconds * float64(time.Second))
	for name, pool := range map[string]*sql.DB{"requests": db, "background": BackgroundDB(db)} {
		pools.Go(func() {
			// Whoever reads rests in the middle: PostgreSQL can't send, for nobody reads.
			rows, err := pool.QueryContext(t.Context(), `SELECT repeat(md5(n::text),320) FROM generate_series(1,5000) n`) // 50 MB
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			defer rows.Close()
			n := 0
			for ; rows.Next(); n++ {
				if n == 1000 {
					time.Sleep(pause)
				}
			}
			if rows.Err() != nil || n != 5000 {
				t.Errorf("%s: a reader that rested for %s got %d of 5000 rows: %v", name, pause, n, rows.Err())
			}
		})
	}
	pools.Go(func() {
		// PostgreSQL rests in the middle: Ether can't send.
		conn, err := BackgroundDB(db).Conn(t.Context())
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		err = conn.Raw(func(c any) error {
			pg := c.(interface{ PgxConn() *pgx.Conn }).PgxConn()
			for _, query := range []string{`CREATE TEMP TABLE rests (n INT, v TEXT)`,
				`CREATE FUNCTION pg_temp.rests() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.n=10 THEN PERFORM pg_sleep(` + fmt.Sprint(seconds) + `); END IF; RETURN NEW; END $$`,
				`CREATE TRIGGER rests BEFORE INSERT ON rests FOR EACH ROW EXECUTE FUNCTION pg_temp.rests()`} {
				if _, err := pg.Exec(t.Context(), query); err != nil {
					return err
				}
			}
			value := strings.Repeat("0123456789", 1000)
			n, err := pg.CopyFrom(t.Context(), pgx.Identifier{"rests"}, []string{"n", "v"}, pgx.CopyFromSlice(5000, func(i int) ([]any, error) { return []any{i, value}, nil }))
			if err == nil && n != 5000 {
				err = fmt.Errorf("%d of 5000 rows", n)
			}
			return err
		})
		if err != nil {
			t.Errorf("a COPY that PostgreSQL rested in for %s: %v", pause, err)
		}
	})
	pools.Wait()
}

// awayNet is a PostgreSQL that can't be reached for a while, for the watch and its clock.
type awayNet struct {
	mu    sync.Mutex
	away  bool
	alive map[uint32]bool
}

func (n *awayNet) reached() bool { n.mu.Lock(); defer n.mu.Unlock(); return !n.away }

type awayAsker struct {
	net  *awayNet
	dead bool   // its connection is from before
	then func() // what happens while it asks
}

func (a *awayAsker) end(ctx context.Context, held []pgProc) (map[uint32]bool, error) {
	if a.then != nil {
		defer a.then()
	}
	a.net.mu.Lock()
	defer a.net.mu.Unlock()
	if a.dead = a.dead || a.net.away; a.dead {
		a.net.mu.Unlock()
		<-ctx.Done()
		a.net.mu.Lock()
		return nil, ctx.Err()
	}
	alive := map[uint32]bool{}
	for _, h := range held {
		if a.net.alive[h.pid] {
			alive[h.pid] = true
			delete(a.net.alive, h.pid)
		}
	}
	return alive, nil
}

func (a *awayAsker) close() pgProc { return pgProc{} }

// A place that is given up while the watch asks about others wasn't in the question. It
// isn't free for that: its process is ended first.
func TestAPlaceGivenUpDuringTheQuestionIsAskedAbout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := &awayNet{alive: map[uint32]bool{1: true, 2: true}}
		w := newPGWatch(&pgx.ConnConfig{}, nil)
		places := newPGPlaces(2, w, "test")
		first, err := places.take(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		second, err := places.take(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		asks := 0
		w.connect = func(context.Context) (pgAsker, error) {
			return &awayAsker{net: network, then: func() {
				if asks++; asks == 2 { // the first question has nobody in it
					w.hold(second, pgProc{pid: 2, began: "then"})
				}
			}}, nil
		}
		w.start()
		synctest.Wait()
		w.hold(first, pgProc{pid: 1, began: "then"})
		for range 2 {
			if _, err := places.take(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if len(network.alive) != 0 {
			t.Errorf("both places are free, and %v lives on", network.alive)
		}
		places.close()
		w.close()
	})
}

// Whenever the network comes back, places that were given up are free within the sum of
// what the watch waits for (pgWatchEvery), by a clock that the test moves.
func TestPlacesAreFreeSoonAfterTheNetworkIsBack(t *testing.T) {
	longest := time.Duration(0)
	for away := time.Second; away < 40*time.Second; away += 370 * time.Millisecond {
		synctest.Test(t, func(t *testing.T) {
			network := &awayNet{alive: map[uint32]bool{}}
			w := newPGWatch(&pgx.ConnConfig{}, nil)
			w.connect = func(ctx context.Context) (pgAsker, error) {
				if network.reached() {
					return &awayAsker{net: network}, nil
				}
				ctx, cancel := context.WithTimeout(ctx, pgWatchCall) // as its dialer does
				defer cancel()
				<-ctx.Done() // a call isn't repeated in time
				return nil, ctx.Err()
			}
			places := newPGPlaces(4, w, "test")
			w.start()
			synctest.Wait()
			network.mu.Lock()
			network.away = true
			network.mu.Unlock()
			for pid := range uint32(4) {
				place, err := places.take(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				network.mu.Lock()
				network.alive[pid+1] = true
				network.mu.Unlock()
				w.hold(place, pgProc{pid: pid + 1, began: "then"})
			}
			time.Sleep(away)
			network.mu.Lock()
			network.away = false
			network.mu.Unlock()
			back := time.Now()
			if _, err := places.take(t.Context()); err != nil {
				t.Fatal(err)
			}
			longest = max(longest, time.Since(back))
			places.close()
			w.close()
		})
	}
	if most := pgWatchEvery + pgWatchCall + 2*pgWatchEnded; longest > most {
		t.Errorf("the longest wait after the network was back is %s, want %s", longest, most)
	}
	t.Logf("%s at most", longest)
}

func countedConnector(t *testing.T, cfg *pgx.ConnConfig, places int, opts ...stdlib.OptionOpenDB) *pgConnector {
	c := newPGConnector(cfg, nil, opts...).limit(places, newPGWatch(cfg, nil))
	c.watches = true
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// placesTaken waits for the places to be n.
func placesTaken(t *testing.T, c *pgConnector, n int) {
	t.Helper()
	for end := time.Now().Add(time.Minute); len(c.places.slots) != n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d places taken, want %d", len(c.places.slots), n)
		}
	}
}

// A place that never came back would lock a server out of its database. Every way a
// connection can end gives it back, once.
func TestAConnectionsPlaceAlwaysComesBack(t *testing.T) {
	_, cfg := placesURL(t, "", "places-ways")
	t.Run("closed in order", func(t *testing.T) {
		c := countedConnector(t, cfg, 1)
		for range 3 {
			conn, err := c.Connect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			placesTaken(t, c, 1)
			_ = conn.Close()
			_ = conn.Close()
			placesTaken(t, c, 0)
		}
	})
	t.Run("nobody answers", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		refused := cfg.Copy()
		refused.Host, refused.Port, refused.Fallbacks = "127.0.0.1", uint16(ln.Addr().(*net.TCPAddr).Port), nil
		_ = ln.Close()
		c := countedConnector(t, refused, 1)
		for range 3 {
			if _, err := c.Connect(t.Context()); err == nil {
				t.Fatal("connected to nothing")
			}
			placesTaken(t, c, 0)
		}
	})
	t.Run("refused by what follows the connection", func(t *testing.T) {
		c := countedConnector(t, cfg, 1, stdlib.OptionAfterConnect(func(context.Context, *pgx.Conn) error { return errors.New("no") }))
		if _, err := c.Connect(t.Context()); err == nil {
			t.Fatal("connected")
		}
		placesTaken(t, c, 0)
	})
	t.Run("a call that nobody takes", func(t *testing.T) {
		away := cfg.Copy()
		away.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: ctx.Err()}
		}
		c := countedConnector(t, away, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if _, err := c.Connect(ctx); err == nil || len(c.places.slots) != 0 {
			t.Fatalf("%d places taken after %v", len(c.places.slots), err)
		}
	})
	t.Run("refused at one address, silent at the next", func(t *testing.T) {
		silent, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
		two := cfg.Copy()
		two.Host, two.Fallbacks = "two.invalid", nil
		two.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"127.0.0.2", "127.0.0.3"}, nil }
		calls := 0
		two.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if calls++; calls == 1 {
				return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("refused")}
			}
			return (&net.Dialer{}).DialContext(ctx, network, silent.Addr().String())
		}
		c := newPGConnector(two, nil).limit(1, newPGWatch(cfg, nil))
		defer c.places.watch.close()
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if _, err := c.Connect(ctx); err == nil || calls != 2 || len(c.places.slots) != 1 {
			t.Fatalf("%d places taken after %d calls: %v", len(c.places.slots), calls, err)
		}
		placesTaken(t, c, 0)
	})
	t.Run("out of time while it starts", func(t *testing.T) {
		silent, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
		hanging := cfg.Copy()
		hanging.Host, hanging.Port, hanging.Fallbacks = "127.0.0.1", uint16(silent.Addr().(*net.TCPAddr).Port), nil
		c := newPGConnector(hanging, nil).limit(1, newPGWatch(cfg, nil))
		defer c.places.watch.close()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := c.Connect(ctx); err == nil {
			t.Fatal("connected to silence")
		}
		if len(c.places.slots) != 1 {
			t.Fatal("the place was free while the server may still start the connection")
		}
		placesTaken(t, c, 0)
	})
	t.Run("a query out of time", func(t *testing.T) {
		db := sql.OpenDB(countedConnector(t, cfg, 1))
		defer db.Close()
		for range 3 {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			_, err := db.ExecContext(ctx, `SELECT pg_sleep(60)`)
			cancel()
			if err == nil {
				t.Fatal("slept through")
			}
		}
		if _, err := db.ExecContext(t.Context(), `SELECT 1`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("given up by its user", func(t *testing.T) {
		c := countedConnector(t, cfg, 1)
		db := sql.OpenDB(c)
		defer db.Close()
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
		placesTaken(t, c, 0)
	})
	t.Run("ended by the server", func(t *testing.T) {
		c := countedConnector(t, cfg, 1)
		db := sql.OpenDB(c)
		defer db.Close()
		if _, err := db.ExecContext(t.Context(), `SELECT pg_terminate_backend(pg_backend_pid())`); err == nil {
			t.Fatal("still there")
		}
		// The pool finds out when it uses it again.
		if _, err := db.ExecContext(t.Context(), `SELECT 1`); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		placesTaken(t, c, 0)
	})
	t.Run("asked for by somebody who has gone", func(t *testing.T) {
		c := countedConnector(t, cfg, 1)
		first, err := c.Connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if _, err := c.Connect(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a second connection: %v", err)
		}
		placesTaken(t, c, 1)
		_ = first.Close()
		placesTaken(t, c, 0)
	})
	t.Run("the pool closes", func(t *testing.T) {
		c := countedConnector(t, cfg, 1)
		first, err := c.Connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		waiting := make(chan error, 1)
		go func() { _, err := c.Connect(context.Background()); waiting <- err }()
		time.Sleep(20 * time.Millisecond)
		_ = c.Close()
		if err := <-waiting; !errors.Is(err, errPGPoolClosed) {
			t.Fatalf("who waited: %v", err)
		}
		_ = first.Close()
		placesTaken(t, c, 0)
	})
}

// A server with no room for one more is tried again, by one connection at a time, until
// there is room.
func TestAFullPostgresIsTriedAgain(t *testing.T) {
	_, cfg := placesURL(t, "", "places-full")
	admin, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	const role = "ether_places_full"
	for _, query := range []string{`DROP ROLE IF EXISTS ` + role, `CREATE ROLE ` + role + ` LOGIN PASSWORD 'full' CONNECTION LIMIT 1`} {
		if _, err := admin.Exec(t.Context(), query); err != nil {
			t.Skipf("needs a role of its own: %v", err)
		}
	}
	defer admin.Exec(context.Background(), `DROP ROLE `+role)
	limited := cfg.Copy()
	limited.User, limited.Password = role, "full"
	c := countedConnector(t, limited, 4)
	first, err := c.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	_, err = c.Connect(ctx)
	cancel()
	if !pgRefused(err) {
		t.Fatalf("beside the only one: %v", err)
	}
	placesTaken(t, c, 1)
	second := make(chan error, 1)
	go func() {
		conn, err := c.Connect(context.Background())
		if err == nil {
			_ = conn.Close()
		}
		second <- err
	}()
	time.Sleep(200 * time.Millisecond)
	_ = first.Close()
	if err := <-second; err != nil {
		t.Fatalf("after there was room: %v", err)
	}
	placesTaken(t, c, 0)
}

func TestPostgresRoom(t *testing.T) {
	db := OpenTest(t)
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL only")
	}
	var most int
	if err := db.QueryRowContext(t.Context(), `SELECT current_setting('max_connections')::int`).Scan(&most); err != nil {
		t.Fatal(err)
	}
	if room, err := PostgresRoom(t.Context(), db); err != nil || room >= most || room < most-20 {
		t.Fatalf("room for %d of %d, %v", room, most, err)
	}
}
