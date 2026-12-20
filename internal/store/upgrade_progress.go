package store

import (
	"context"
	"database/sql"
	"runtime"
	"sync"
	"sync/atomic"
	"weak"
)

// upgradeTally counts the parts of a PostgreSQL upgrade that finish after
// the server listens: the migrations RunDeferredPostgresIndexes found
// unrecorded when it started, and the fills a component reports with
// TrackUpgradeWork. SQLite keeps no tally. The steps of its online upgrade
// are the parts.
type upgradeTally struct{ steps, done atomic.Int64 }

var upgradeTallies sync.Map // weak.Pointer[sql.DB] -> *upgradeTally

func upgradeTallyOf(db *sql.DB) *upgradeTally {
	key := weak.Make(db)
	if v, ok := upgradeTallies.Load(key); ok {
		return v.(*upgradeTally)
	}
	v, loaded := upgradeTallies.LoadOrStore(key, &upgradeTally{})
	if !loaded {
		runtime.AddCleanup(db, func(k weak.Pointer[sql.DB]) {
			upgradeTallies.Delete(k)
		}, key)
	}
	return v.(*upgradeTally)
}

// UpgradeProgress is how far the part of db's upgrade that finishes after
// the server listens has come, for the console to show. It reads no rows.
// On SQLite it is OnlineUpgrade. On PostgreSQL it counts what this process
// found left to do since it started, whichever node does the work.
func UpgradeProgress(ctx context.Context, db *sql.DB) OnlineUpgradeStatus {
	if db == nil {
		return OnlineUpgradeStatus{}
	}
	if DialectOf(db) != Postgres {
		return OnlineUpgrade(ctx, db)
	}
	v, ok := upgradeTallies.Load(weak.Make(db))
	if !ok {
		return OnlineUpgradeStatus{}
	}
	tally := v.(*upgradeTally)
	// A part is counted before it can finish, so done is read first.
	done := tally.done.Load()
	return OnlineUpgradeStatus{Steps: int(tally.steps.Load()), Done: int(done)}
}

// TrackUpgradeWork counts one more part of db's upgrade that is finishing
// after the server listens, for UpgradeProgress. The caller runs finished
// once when that part is complete. It does nothing on SQLite.
func TrackUpgradeWork(db *sql.DB) (finished func()) {
	if db == nil || DialectOf(db) != Postgres {
		return func() {}
	}
	tally := upgradeTallyOf(db)
	tally.steps.Add(1)
	var once sync.Once
	return func() { once.Do(func() { tally.done.Add(1) }) }
}

// recordedMigrations is every migration db has a receipt for.
func recordedMigrations(ctx context.Context, db *sql.DB) (map[migrationVersion]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT component, version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recorded := map[migrationVersion]bool{}
	for rows.Next() {
		var m migrationVersion
		if err := rows.Scan(&m.component, &m.version); err != nil {
			return nil, err
		}
		recorded[m] = true
	}
	return recorded, rows.Err()
}
