package store

import (
	"sync"
	"sync/atomic"

	"modernc.org/sqlite"
)

// Work accounting counts the pages SQLite reads for each statement on one
// database file. The upgrade guardrail test uses it to show that what an
// open does before the server listens does not follow the size of the data.
// Pages read are the same on every run of the same statements against the
// same file, which wall time never is. Nothing is counted, and nothing
// changes, unless a test asks.

// SQLiteStatementWork is what one statement text cost while accounting ran.
type SQLiteStatementWork struct {
	// Runs is how often the statement finished.
	Runs int
	// Pages is how many database pages those runs asked the page cache for,
	// whether or not they were cached.
	Pages int64
}

type sqliteWork struct {
	mu         sync.Mutex
	statements map[string]SQLiteStatementWork
}

var sqliteWorkAccounts atomic.Int32

// AccountSQLiteWork starts counting for the database file at path. Call it
// before the file is opened: memory mapping is off for databases opened
// while any accounting runs, because mapped pages bypass the page cache.
// stop ends the accounting; SQLiteWork still answers afterwards.
func AccountSQLiteWork(path string) (stop func()) {
	gate := gateFor(sqliteFileURI(path))
	if gate == nil {
		return func() {}
	}
	gate.work.Store(&sqliteWork{statements: map[string]SQLiteStatementWork{}})
	sqliteWorkAccounts.Add(1)
	var once sync.Once
	return func() { once.Do(func() { sqliteWorkAccounts.Add(-1) }) }
}

// SQLiteWork returns what each statement has cost on the database file at
// path since AccountSQLiteWork, keyed by its text.
func SQLiteWork(path string) map[string]SQLiteStatementWork {
	gate := gateFor(sqliteFileURI(path))
	if gate == nil {
		return nil
	}
	work := gate.work.Load()
	if work == nil {
		return nil
	}
	work.mu.Lock()
	defer work.mu.Unlock()
	out := make(map[string]SQLiteStatementWork, len(work.statements))
	for query, cost := range work.statements {
		out[query] = cost
	}
	return out
}

// accountWork adds the pages this connection read since its last statement
// finished. database/sql serialises a connection, so the counters are read
// between statements.
func (c *sqliteConn) accountWork(query string) {
	if c.gate == nil {
		return
	}
	work := c.gate.work.Load()
	status, ok := c.inner.(sqlite.DBStatus)
	if work == nil || !ok {
		return
	}
	hit, _, hitErr := status.Status(sqlite.DBStatusCacheHit, true)
	miss, _, missErr := status.Status(sqlite.DBStatusCacheMiss, true)
	if hitErr != nil || missErr != nil {
		return
	}
	work.mu.Lock()
	cost := work.statements[query]
	cost.Runs++
	cost.Pages += int64(hit) + int64(miss)
	work.statements[query] = cost
	work.mu.Unlock()
}
