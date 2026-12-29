package store

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// People go before background work, whoever leaves gives the place on, and one that hangs
// holds the others up for a while only.
func TestSchemaLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var line schemaLine
		person := perftrace.WithOrigin(t.Context(), "http plex")
		loop := perftrace.WithOrigin(t.Context(), "loop")
		leave, err := line.enter(t.Context(), always(false))
		if err != nil {
			t.Fatal(err)
		}
		came := make(chan string, 10)
		stand := func(ctx context.Context, name string) {
			go func() {
				leave, err := line.enter(ctx, firstInLine(ctx))
				if err != nil {
					name += " left"
				}
				came <- name
				leave()
			}()
			synctest.Wait()
		}
		gone, goes := context.WithCancel(person)
		stand(loop, "loop")
		stand(gone, "gone")
		stand(person, "person")
		goes()
		if got := <-came; got != "gone left" {
			t.Fatalf("%q came first", got)
		}
		began := time.Now()
		leave()
		for _, want := range []string{"person", "loop"} {
			if got := <-came; got != want {
				t.Fatalf("%q came before %q", got, want)
			}
		}
		if waited := time.Since(began); waited != 0 {
			t.Fatalf("they waited %s for nobody", waited)
		}
		if leave, err = line.enter(t.Context(), always(false)); err != nil {
			t.Fatal(err)
		}
		waitsFor := true
		stand(withFirstInLine(person, func() bool { return waitsFor }), "nobody waits for it any more")
		stand(person, "person")
		waitsFor = false
		leave()
		if got := <-came; got != "person" {
			t.Fatalf("%q came before the person", got)
		}
		<-came
		if _, err := line.enter(t.Context(), always(false)); err != nil { // hangs
			t.Fatal(err)
		}
		stand(person, "after the limit")
		if <-came; time.Since(began) != schemaLineLimit {
			t.Fatalf("waited %s for one that hangs, want %s", time.Since(began), schemaLineLimit)
		}
		stand(loop, "nobody's, after its limit")
		if <-came; time.Since(began) != schemaLineLimit+schemaLineLimitLast {
			t.Fatalf("one that nobody waits for left the line after %s, want %s", time.Since(began)-schemaLineLimit, schemaLineLimitLast)
		}
	})
}

// After a change of the schema by background work some idle connections have read it
// before anybody asks, and a question gets one of those. Every other one reads it in turn.
func TestConnectionsReadAChangedSchemaInTurn(t *testing.T) {
	ctx := t.Context()
	db, gate, _ := openHoldDB(t)
	pool := sqlitePoolOf(db)
	const readers = schemaFreshIdle + 3
	var conns []*sql.Conn
	for range readers {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM hold_rows`).Scan(new(int)); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	change := func(n int) {
		t.Helper()
		if err := RunChunkTx(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE another_%d(x)`, n))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (fresh, idle int) {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		for _, conn := range pool.idle {
			if conn.schemaRead() {
				fresh++
			}
		}
		return fresh, len(pool.idle)
	}
	// While they were in use others were begun ahead. One that is finished after the change
	// has read it by itself, beside those that are counted here.
	for opening(gate) != 0 {
		runtime.Gosched()
	}
	change(1)
	for fresh, _ := count(); fresh < schemaFreshIdle || gate.schemaFreshening.Load(); fresh, _ = count() {
		runtime.Gosched()
	}
	if fresh, idle := count(); fresh != schemaFreshIdle || idle < readers {
		t.Fatalf("%d of %d idle connections have read the schema, want %d of %d", fresh, idle, schemaFreshIdle, readers)
	}

	// Somebody reads it, for long: a question is answered all the same.
	leave, err := gate.schema.enter(ctx, always(false))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM another_1`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	// Nobody has read this one, so the question waits for its turn.
	if _, err := db.ExecContext(ctx, `CREATE TABLE another_2(x)`); err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	for _, conn := range pool.idle {
		conn.schemaSeen = 0 // the writer's own has
	}
	pool.mu.Unlock()
	answered := make(chan error, 1)
	go func() {
		answered <- db.QueryRowContext(ctx, `SELECT COUNT(*) FROM another_2`).Scan(new(int))
	}()
	for waiting := 0; waiting == 0; runtime.Gosched() {
		gate.schema.mu.Lock()
		waiting = len(gate.schema.waiting)
		gate.schema.mu.Unlock()
	}
	select {
	case err := <-answered:
		t.Fatalf("answered out of turn: %v", err)
	default:
	}
	leave()
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
	// What only looks like a change is none.
	before := gate.schemaCount.Load()
	if _, err := db.ExecContext(ctx, `CREATE TEMP TABLE mine(x); INSERT INTO hold_rows(v) VALUES (x'aa')`); err != nil {
		t.Fatal(err)
	}
	if now := gate.schemaCount.Load(); now != before {
		t.Errorf("%d changes counted for none", now-before)
	}
}

// The others are told of a change before its commit. Whoever reads the schema in between
// has read the old one, and is not up to date.
func TestASchemaReadBeforeTheCommitIsTheOldOne(t *testing.T) {
	ctx := t.Context()
	db, gate, _ := openHoldDB(t)
	pool := sqlitePoolOf(db)
	conn, err := pool.take(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.put(conn, true) }()
	looks := func() bool {
		conn.lookAtSchema(ctx)
		return conn.schemaRead()
	}
	if !looks() {
		t.Fatal("nothing has changed, and it is not up to date")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE another(x)`); err != nil {
		t.Fatal(err)
	}
	version, ok := conn.schemaVersion(ctx)
	if !ok {
		t.Fatal("no number")
	}
	// What Commit does first (changedSchema).
	gate.schemaVersion.Store(version + 1)
	gate.schemaCount.Add(1)
	if looks() {
		t.Error("up to date with the schema from before the commit")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !looks() {
		t.Error("not up to date after the commit")
	}
	// A commit that fails leaves the old one.
	gate.schemaCount.Add(1)
	gate.schemaVersion.Store(0)
	if !looks() {
		t.Error("not up to date after a commit that failed")
	}
}
