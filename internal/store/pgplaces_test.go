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
	"sync"
	"sync/atomic"
	"testing"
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
