package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync"
)

// sqlitePoolConnector configures trusted store PRAGMAs on each connection
// before handing it to SQL, with the checkout's context.
type sqlitePoolConnector struct {
	dsn      string
	pragmas  []string
	readOnly bool
}

func (c *sqlitePoolConnector) Driver() driver.Driver {
	return sqliteCachedDriver
}

func (c *sqlitePoolConnector) Connect(ctx context.Context) (driver.Conn, error) {
	sc, err := sqliteCachedDriver.open(c.dsn)
	if err != nil {
		return nil, err
	}
	sc.backgroundRetire = true
	sc.readOnlyPool = c.readOnly
	exec := sc.inner.(driver.ExecerContext)
	for _, pragma := range c.pragmas {
		if _, err := exec.ExecContext(ctx, "PRAGMA "+pragma, nil); err != nil {
			if ctx.Err() != nil {
				_ = retireSQLiteConnection(sc.closeNative)
			} else {
				_ = sc.Close()
			}
			return nil, fmt.Errorf("configure SQLite %s: %w", pragma, sc.gate.observeIO(err))
		}
	}
	// Session setup runs after the pragmas: changing temp_store drops
	// the connection's TEMP schema, which would wipe anything a setup
	// installed during Open.
	if !c.readOnly {
		sc.sessionReady = runSQLiteSessionSetups(ctx, sc.inner)
	}
	return sc, nil
}

func openSQLitePool(dsn string, connections int, readOnly bool, pragmas ...string) *sql.DB {
	db := sql.OpenDB(&sqlitePoolConnector{dsn: dsn, pragmas: pragmas, readOnly: readOnly})
	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)
	db.SetConnMaxIdleTime(sqliteConnIdleTime)
	return db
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
	r.running = true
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
