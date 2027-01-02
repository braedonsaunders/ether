package store

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// takeAll holds every connection of the shared pool in the middle of a read.
func takeAll(ctx context.Context, t *testing.T, db *sql.DB) (giveBack func()) {
	t.Helper()
	var held []func()
	for range sqliteIdleConns {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_schema`)
		if err != nil || !rows.Next() {
			t.Fatal(err)
		}
		held = append(held, func() { rows.Close(); conn.Close() })
	}
	return func() {
		for _, done := range held {
			done()
		}
	}
}

func openForSaves(ctx context.Context, t *testing.T) (*sql.DB, *sqliteConns, *savePools) {
	t.Helper()
	db, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE saved(id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	KeepForSaves(ctx, db, poolTestGuard)
	pool := sqlitePoolOf(db)
	return db, pool, pool.saves.Load()
}

// With every connection in the middle of a long read, a save and what it reads get one,
// and nobody else does.
func TestASaveHasAConnectionWhenAllAreTaken(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, pool, saves := openForSaves(ctx, t)
	giveBack := takeAll(ctx, t, db)
	press, answered := WithPressed(ctx)
	defer answered()
	for i := range 3 {
		tx, err := db.BeginTx(press, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(press, `INSERT INTO saved VALUES(?)`, i); err != nil {
			t.Fatal(err)
		}
		// What it reads beside its transaction takes the others.
		var n int
		if err := db.QueryRowContext(press, `SELECT COUNT(*) FROM saved`).Scan(&n); err != nil || n != i {
			t.Fatalf("%d rows, %v", n, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// A loop's write has the writer's turn like anybody's. Its read is no save.
	if _, err := db.ExecContext(ctx, `INSERT INTO saved VALUES(7)`); err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context, what string) {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := db.ExecContext(ctx, `SELECT 1`); done <- err }()
		reach(ctx, t, what+" to wait", func() bool { _, waiting := poolState(pool); return waiting == 1 })
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("%s got %v", what, err)
		}
	}
	read(ctx, "a list")
	answered()
	read(press, "what goes on behind the answer")
	giveBack()
	for _, p := range []*sqliteConns{saves.writer, saves.pressed} {
		if held, waiting := poolState(p); held != 0 || waiting != 0 || len(p.idle) != p.capacity {
			t.Errorf("%d held, %d wait, %d of %d ready afterwards", held, waiting, len(p.idle), p.capacity)
		}
	}
}

// However many of them read, the writer finds one.
func TestReadsNeverTakeTheWritersConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, _, saves := openForSaves(ctx, t)
	giveBack := takeAll(ctx, t, db)
	defer giveBack()
	press, answered := WithPressed(ctx)
	defer answered()
	for range sqlitePressedConns {
		conn, err := db.Conn(press)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		rows, err := conn.QueryContext(press, `SELECT name FROM sqlite_schema`)
		if err != nil || !rows.Next() {
			t.Fatal(err)
		}
		defer rows.Close()
	}
	if held, _ := poolState(saves.pressed); held != sqlitePressedConns {
		t.Fatalf("%d of the reads' connections are held", held)
	}
	if _, err := db.ExecContext(press, `INSERT INTO saved VALUES(1)`); err != nil {
		t.Fatal(err)
	}
}

// Requests that save hold what others of them wait for, and the lists have all the rest.
// Once the lists end, each has its answer. request begins another one.
func TestSavesNeverWaitForEachOther(t *testing.T) {
	const insert, count = `INSERT INTO saved DEFAULT VALUES`, `SELECT COUNT(*) FROM saved`
	ask := func(ctx context.Context, db *sql.DB) error {
		var n int
		return db.QueryRowContext(ctx, count).Scan(&n)
	}
	// reads leaves a read of the request open.
	reads := func(ctx context.Context, t *testing.T, db *sql.DB) *sql.Rows {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema`)
		if err != nil || !rows.Next() {
			t.Fatal(err)
		}
		return rows
	}
	// Each row returns what goes on by itself, and how many of it wait for a connection
	// and for the writer's turn while the lists go on.
	for name, begin := range map[string]func(func() context.Context, *testing.T, *sql.DB) (work []func() error, conns, turns int){
		"two that each read and ask one thing more": func(request func() context.Context, t *testing.T, db *sql.DB) ([]func() error, int, int) {
			var work []func() error
			for range 2 {
				press := request()
				rows := reads(press, t, db)
				work = append(work, func() error { defer rows.Close(); return ask(press, db) })
			}
			return work, 2, 0
		},
		"one that asks three things at once": func(request func() context.Context, t *testing.T, db *sql.DB) ([]func() error, int, int) {
			press := request()
			first, second := reads(press, t, db), reads(press, t, db)
			return []func() error{func() error { defer first.Close(); defer second.Close(); return ask(press, db) }}, 1, 0
		},
		"one that reads beside its save, and two that read and save": func(request func() context.Context, t *testing.T, db *sql.DB) ([]func() error, int, int) {
			press := request()
			tx, err := db.BeginTx(press, nil)
			if err != nil {
				t.Fatal(err)
			}
			work := []func() error{func() error {
				defer tx.Rollback()
				if err := ask(press, db); err != nil {
					return err
				}
				return tx.Commit()
			}}
			for range 2 {
				press := request()
				rows := reads(press, t, db)
				work = append(work, func() error {
					defer rows.Close()
					_, err := db.ExecContext(press, insert)
					return err
				})
			}
			return work, 1, 2
		},
		"one that keeps its connection from one save to the next": func(request func() context.Context, t *testing.T, db *sql.DB) ([]func() error, int, int) {
			press, other := request(), request()
			conn, err := db.Conn(press)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(press, insert); err != nil {
				t.Fatal(err)
			}
			pool, gate := sqlitePoolOf(db), gateOfDB(press, db)
			return []func() error{
				func() error { _, err := db.ExecContext(other, insert); return err },
				func() error {
					defer conn.Close()
					reach(press, t, "the other to have the turn", func() bool {
						_, waiting := poolState(pool)
						return waiting == 1 && len(gate.slot) == 1
					})
					_, err := conn.ExecContext(press, insert)
					return err
				},
			}, 1, 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
			defer cancel()
			db, pool, saves := openForSaves(ctx, t)
			giveBack := takeAll(ctx, t, db)
			work, conns, turns := begin(func() context.Context {
				press, answered := WithPressed(ctx)
				t.Cleanup(answered)
				return press
			}, t, db)
			done := make(chan error, len(work))
			for _, do := range work {
				go func() { done <- do() }()
			}
			reach(ctx, t, "all to wait", func() bool {
				_, waiting := poolState(pool)
				queued, _ := writersQueued(gateOfDB(ctx, db))
				return waiting == conns && queued == turns
			})
			giveBack()
			for range work {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
			for _, p := range pool.withSaves() {
				if held, waiting := poolState(p); held != 0 || waiting != 0 {
					t.Errorf("%d held, %d wait afterwards", held, waiting)
				}
			}
			if len(saves.writer.idle) != sqliteWriterConns || len(saves.pressed.idle) != sqlitePressedConns {
				t.Errorf("%d and %d are ready afterwards", len(saves.writer.idle), len(saves.pressed.idle))
			}
		})
	}
}

// The first list that ends serves whoever saves, before the lists that came earlier.
func TestASaveGoesBeforeTheListsInTheLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, _ := newTestConns(1)
		root.keepForSaves(t.Context(), time.Second)
		synctest.Wait()
		kept := root.saves.Load().pressed
		take := func(kept *sqliteConns) *sqliteConn {
			t.Helper()
			conn, _, err := root.takeAlso(t.Context(), false, kept)
			if err != nil {
				t.Fatal(err)
			}
			return conn
		}
		held := []*sqliteConn{take(nil), take(kept), take(kept)}
		order := make(chan string, 4)
		for _, who := range []string{"list", "list", "save", "save"} {
			go func() {
				own := kept
				if who == "list" {
					own = nil
				}
				conn, from, err := root.takeAlso(t.Context(), false, own)
				if err != nil {
					t.Error(err)
					return
				}
				order <- who
				_ = from.put(conn, true)
			}()
			synctest.Wait()
		}
		_ = root.put(held[0], true)
		synctest.Wait()
		for _, want := range []string{"save", "save", "list", "list"} {
			if got := <-order; got != want {
				t.Errorf("%s where the %s should be", got, want)
			}
		}
		for _, conn := range held[1:] {
			_ = kept.put(conn, true)
		}
		if err := root.close(); err != nil {
			t.Fatal(err)
		}
	})
}

// Many of all kinds at once, some of whom give up, on a disk where opening one can fail.
// Nobody waits for ever: synctest ends a run in which all do.
func TestSavesAndListsAllGetTheirConnections(t *testing.T) {
	for seed := range uint64(60) {
		synctest.Test(t, func(t *testing.T) {
			root, _ := newTestConns(3 + int(seed%3))
			quick := root.open
			var mu sync.Mutex
			rng := rand.New(rand.NewPCG(seed, 2))
			pick := func(n int) int { mu.Lock(); defer mu.Unlock(); return rng.IntN(n) }
			root.open = func(ctx context.Context) (*sqliteConn, error) {
				select {
				case <-time.After(time.Duration(pick(40)) * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if pick(6) == 0 {
					return nil, errors.New("not this time")
				}
				return quick(ctx)
			}
			root.keepForSaves(t.Context(), time.Second)
			saves := root.saves.Load()
			// As many as this ask more while they read: with a list on each of the others
			// that would be all the pool has.
			nested, turn := make(chan struct{}, 2), make(chan struct{}, 1)
			var hold func(kept *sqliteConns, writer bool, more int)
			hold = func(kept *sqliteConns, writer bool, more int) {
				ctx, cancel := t.Context(), context.CancelFunc(func() {})
				if pick(3) == 0 {
					ctx, cancel = context.WithTimeout(ctx, time.Duration(1+pick(80))*time.Millisecond)
				}
				defer cancel()
				conn, from, err := root.takeAlso(ctx, writer, kept)
				if err != nil {
					return
				}
				time.Sleep(time.Duration(pick(50)) * time.Millisecond)
				if more > 0 {
					hold(saves.pressed, false, more-1)
				}
				_ = from.put(conn, pick(10) != 0)
			}
			var callers sync.WaitGroup
			for range 60 {
				callers.Go(func() {
					time.Sleep(time.Duration(pick(200)) * time.Millisecond)
					switch pick(4) {
					case 0, 1:
						hold(nil, false, 0)
					case 2:
						nested <- struct{}{}
						hold(saves.pressed, false, 1)
						<-nested
					case 3:
						turn <- struct{}{}
						hold(saves.writer, true, 0)
						<-turn
					}
				})
			}
			callers.Wait()
			time.Sleep(time.Second)
			for _, p := range root.withSaves() {
				if held, waiting := poolState(p); held != 0 || waiting != 0 || p.live > p.capacity {
					t.Errorf("seed %d: %d held, %d wait, %d of %d places after everybody has left", seed, held, waiting, p.live, p.capacity)
				}
			}
			if err := root.close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// One that breaks is replaced before the next save, and whoever is about to replace the
// file finds all of them closed.
func TestConnectionsForSavesAreReplacedAndClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), poolTestGuard)
	defer cancel()
	db, pool, saves := openForSaves(ctx, t)
	broken, err := saves.writer.take(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&stmtConn{pool: saves.writer, sqliteConn: broken}).Close(); err != nil {
		t.Fatal(err)
	}
	reach(ctx, t, "another in its place", func() bool {
		saves.writer.mu.Lock()
		defer saves.writer.mu.Unlock()
		return len(saves.writer.idle) == 1 && saves.writer.idle[0] != broken
	})
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Raw(func(raw any) error {
		c := raw.(*stmtConn)
		if err := c.attach(ctx, true); err != nil {
			return err
		}
		c.retireWithCheckout()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range pool.withSaves() {
		p.mu.Lock()
		if p.live != 0 {
			t.Errorf("%d connections are open where the file is about to be replaced", p.live)
		}
		p.mu.Unlock()
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO saved VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range pool.withSaves() {
		if p.mu.Lock(); p.live != 0 || !p.closed {
			t.Errorf("%d connections are open after the close", p.live)
		}
		p.mu.Unlock()
	}
}

// The start doesn't wait for a slow disk without an end, and a save uses the shared pool
// until they are there.
func TestTheStartWaitsOnlySoLongForConnectionsForSaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, _ := newTestConns(4)
		quick, disk := root.open, make(chan struct{})
		root.open = func(ctx context.Context) (*sqliteConn, error) {
			select {
			case <-disk:
				return quick(ctx)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		began := time.Now()
		root.keepForSaves(t.Context(), 10*time.Second)
		if waited := time.Since(began); waited != 10*time.Second {
			t.Errorf("the start waited %v", waited)
		}
		saves := root.saves.Load()
		close(disk)
		synctest.Wait()
		if len(saves.writer.idle) != sqliteWriterConns || len(saves.pressed.idle) != sqlitePressedConns {
			t.Errorf("%d and %d are ready behind the start", len(saves.writer.idle), len(saves.pressed.idle))
		}
		if err := root.close(); err != nil {
			t.Fatal(err)
		}
	})
}
