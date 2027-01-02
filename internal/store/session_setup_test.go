package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
)

// While an upgrade runs, tables that a commit work needs are missing for hours. Each
// connection asks for them once, and again when the schema has changed: the first write
// after a step has made them is followed by the work, on every connection there is.
func TestMissingCommitWorkIsAskedForOncePerSchema(t *testing.T) {
	var setups atomic.Int64
	var broken atomic.Bool
	work := &SQLiteCommitWork{Name: "late", Tables: []string{"late_source"},
		Setup: func(ctx context.Context, session SQLiteSession) (bool, error) {
			setups.Add(1)
			if broken.Load() {
				return false, errors.New("broken")
			}
			ready, err := session.QueryBoolContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='late_source')`)
			if err != nil || !ready {
				return false, err
			}
			return true, session.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS late_queued(id INTEGER PRIMARY KEY);
CREATE TEMP TRIGGER IF NOT EXISTS late_queue AFTER INSERT ON main.late_source BEGIN INSERT INTO late_queued VALUES(NEW.id); END;`)
		},
		Pending: `SELECT EXISTS(SELECT 1 FROM temp.late_queued)`,
		Run: func(ctx context.Context, conn SQLiteWorkConn) error {
			for _, statement := range []string{`INSERT INTO main.late_done SELECT id FROM temp.late_queued`, `DELETE FROM temp.late_queued`} {
				if _, err := conn.Exec(ctx, statement); err != nil {
					return err
				}
			}
			return nil
		}}
	sqliteCommitWorks.Lock()
	sqliteCommitWorks.works = append(sqliteCommitWorks.works, work)
	sqliteCommitWorks.Unlock()
	t.Cleanup(func() {
		sqliteCommitWorks.Lock()
		defer sqliteCommitWorks.Unlock()
		sqliteCommitWorks.works = slices.DeleteFunc(sqliteCommitWorks.works, func(w *SQLiteCommitWork) bool { return w == work })
	})
	ctx := t.Context()
	db, _, err := OpenWith(ctx, Options{DataDir: t.TempDir(), Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	// each has four connections at once run something.
	each := func(run func(*sql.Conn, int)) {
		t.Helper()
		var conns []*sql.Conn
		for i := range 4 {
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, conn)
			if _, err := conn.ExecContext(ctx, `SELECT 1`); err != nil {
				t.Fatal(err)
			}
			if run != nil {
				run(conn, i)
			}
		}
		for _, conn := range conns {
			conn.Close()
		}
	}
	each(nil)
	// Beside four in use others are opened ahead, which are set up once as well.
	pool := sqlitePoolOf(db)
	reach(ctx, t, "the connections opened ahead", func() bool {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return len(pool.opening) == 0
	})
	before := setups.Load()
	for range 100 {
		exec(`UPDATE schema_migrations SET version=version WHERE 0`)
	}
	each(nil)
	if n := setups.Load() - before; n != 0 {
		t.Errorf("%d setups in 104 checkouts without a change of the schema", n)
	}

	// A step makes the tables. Every connection that was there before does the work of its
	// first write.
	exec(`CREATE TABLE late_source(id INTEGER PRIMARY KEY); CREATE TABLE late_done(id INTEGER PRIMARY KEY);`)
	each(func(conn *sql.Conn, i int) {
		if _, err := conn.ExecContext(ctx, `INSERT INTO late_source VALUES(?)`, i+1); err != nil {
			t.Fatal(err)
		}
	})
	var done int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM late_done`).Scan(&done); err != nil || done != 4 {
		t.Fatalf("the work was done for %d of 4 writes, %v", done, err)
	}

	// A connection that loses its TEMP schema prepares again, and one whose setup failed
	// tries at each checkout.
	drop := func() {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS temp.late_queue; DROP TABLE IF EXISTS temp.late_queued`); err != nil {
			t.Fatal(err)
		}
		if err := conn.Raw(func(raw any) error { raw.(*stmtConn).sqliteConn.dropSession(); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	db.SetMaxOpenConns(1)
	drop()
	before = setups.Load()
	exec(`INSERT INTO late_source VALUES(9)`)
	if n := setups.Load() - before; n != 1 {
		t.Errorf("%d setups after the TEMP schema was dropped, want 1", n)
	}
	broken.Store(true)
	drop()
	before = setups.Load()
	for id := range 3 {
		exec(`INSERT INTO late_source VALUES(?)`, 20+id)
	}
	if n := setups.Load() - before; n != 3 {
		t.Errorf("%d setups in 3 checkouts of a connection whose setup fails", n)
	}
}
