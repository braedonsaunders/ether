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
	conn, err := sqliteCachedDriver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	sc := conn.(*stmtConn)
	sc.backgroundRetire = true
	sc.readOnlyPool = c.readOnly
	exec := sc.inner.(driver.ExecerContext)
	for _, pragma := range c.pragmas {
		if _, err := exec.ExecContext(ctx, "PRAGMA "+pragma, nil); err != nil {
			if ctx.Err() != nil {
				_ = retireSQLiteConnection(sc.closeNative)
			} else {
				_ = conn.Close()
			}
			return nil, fmt.Errorf("configure SQLite %s: %w", pragma, sc.gate.observeIO(err))
		}
	}
	// Session setup runs after the pragmas: changing temp_store drops
	// the connection's TEMP schema, which would wipe anything a setup
	// installed during Open.
	sc.sessionReady = runSQLiteSessionSetups(ctx, sc.inner)
	return conn, nil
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
var sqliteRetiredConnections = make(chan func() error, sqliteIdleConns)
var sqliteStartCloser sync.Once

func retireSQLiteConnection(closeNative func() error) error {
	sqliteStartCloser.Do(func() {
		go func() {
			for closeNative := range sqliteRetiredConnections {
				_ = closeNative()
			}
		}()
	})
	select {
	case sqliteRetiredConnections <- closeNative:
		return nil
	default:
		return closeNative()
	}
}
