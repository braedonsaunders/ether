package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// LockKey makes "read, then write" atomic across connections: concurrent
// increments through a read-modify-write never lose an update.
func TestLockKeySerialisesReadModifyWrite(t *testing.T) {
	ctx := context.Background()
	db := OpenTest(t)
	d := DialectOf(db)
	if _, err := db.ExecContext(ctx, `INSERT INTO storetest_links(id, label) VALUES(1, '0')`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var failed atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				failed.Add(1)
				return
			}
			defer tx.Rollback()
			if err := LockKey(ctx, d, tx, "storetest:counter"); err != nil {
				failed.Add(1)
				return
			}
			var label string
			if err := tx.QueryRowContext(ctx, `SELECT label FROM storetest_links WHERE id=1`).Scan(&label); err != nil {
				failed.Add(1)
				return
			}
			time.Sleep(5 * time.Millisecond) // widen the race window
			if _, err := tx.ExecContext(ctx, `UPDATE storetest_links SET label=? WHERE id=1`, label+"x"); err != nil {
				failed.Add(1)
				return
			}
			if err := tx.Commit(); err != nil {
				failed.Add(1)
			}
		}()
	}
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d transactions failed", failed.Load())
	}
	var label string
	if err := db.QueryRowContext(ctx, `SELECT label FROM storetest_links WHERE id=1`).Scan(&label); err != nil {
		t.Fatal(err)
	}
	if label != "0xxxxxxxx" {
		t.Fatalf("label = %q: lost updates", label)
	}
}

func TestLockKeyNilTxAndHashStable(t *testing.T) {
	if err := LockKey(context.Background(), Postgres, nil, "k"); err != nil {
		t.Fatal(err)
	}
	first, again := lockHash("a"), lockHash("a")
	if first != again || first == lockHash("b") {
		t.Fatal("lock hash must be stable and key-specific")
	}
}

// SessionLock excludes a second holder of the same key until unlock, and
// is a no-op (nil, nil) on SQLite.
func TestSessionLockExcludesUntilUnlock(t *testing.T) {
	ctx := context.Background()
	db := OpenTest(t)
	unlock, err := SessionLock(ctx, db, "site:a")
	if err != nil {
		t.Fatal(err)
	}
	if DialectOf(db) != Postgres {
		if unlock != nil {
			t.Fatal("SQLite session lock should be nil")
		}
		return
	}
	acquired := make(chan func(), 1)
	go func() {
		u, err := SessionLock(ctx, db, "site:a")
		if err != nil {
			t.Error(err)
			return
		}
		acquired <- u
	}()
	select {
	case <-acquired:
		t.Fatal("second holder got the lock while the first held it")
	case <-time.After(300 * time.Millisecond):
	}
	// A different key is independent.
	other, err := SessionLock(ctx, db, "site:b")
	if err != nil {
		t.Fatal(err)
	}
	other()
	unlock()
	select {
	case u := <-acquired:
		u()
	case <-time.After(2 * time.Minute):
		t.Fatal("second holder never got the lock after unlock")
	}
	// Waiting honours ctx.
	unlock, _ = SessionLock(ctx, db, "site:a")
	defer unlock()
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := SessionLock(cctx, db, "site:a"); err == nil {
		t.Fatal("waiting past the deadline should fail")
	}
}

func TestPostgresWorkerLeaseLeavesShortLockPoolAvailable(t *testing.T) {
	dsn := pgURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	fixture := OpenTest(t)
	var schema string
	if err := fixture.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := uri.Query()
	query.Set("search_path", schema)
	uri.RawQuery = query.Encode()
	db, _, err := OpenWith(ctx, Options{Driver: "postgres", URL: uri.String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Use the test's schema in the key because advisory locks are scoped
	// to the database, not to the test schema.
	key := schema + ":placement"
	long, acquired, err := TryWorkerSessionLock(ctx, db, key, true)
	if err != nil || !acquired {
		t.Fatalf("worker lease: acquired=%v, err=%v", acquired, err)
	}
	t.Cleanup(long.Release)
	var short []func()
	for i := range lockPlacesWork {
		u, acquired, err := TrySessionLock(ctx, db, schema+":short:"+strconv.Itoa(i))
		if err != nil || !acquired {
			t.Fatalf("short lock %d with worker active: acquired=%v, err=%v", i, acquired, err)
		}
		u = sync.OnceFunc(u)
		short = append(short, u)
		t.Cleanup(u)
	}
	short[0]()
	if u, acquired, err := TrySessionLock(ctx, db, key); err != nil || acquired {
		if u != nil {
			u()
		}
		t.Fatalf("exclusive contender while shared worker holds lease: acquired=%v, err=%v", acquired, err)
	}
}

func TestSessionUnlockKeepsAccountingAfterCancellation(t *testing.T) {
	db := OpenTest(t)
	census := StartCensus()
	defer census.Stop()
	ctx, stats := WithQueryStats(perftrace.WithOrigin(t.Context(), "lock holder"))
	ctx, cancel := context.WithCancel(ctx)
	unlock, err := SessionLock(ctx, db, "test:session-accounting")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if DialectOf(db) != Postgres {
		if unlock != nil || stats.Queries() != 0 {
			t.Fatal("SQLite should take no session lock")
		}
		return
	}
	unlock()
	if stats.Queries() != 2 {
		t.Fatalf("expected acquire and release, got %+v", stats.Statements())
	}
	for _, origin := range census.Origins() {
		if origin.Origin == "lock holder" && !origin.Unattributed && origin.Statements == 2 {
			return
		}
	}
	t.Fatalf("lock holder census: %+v", census.Origins())
}

// A sync, an order of the ranks and a new order of the bars hold their locks, and twenty
// people open their first Home: each Home is built at once, without a lock where there is
// no connection for it, and a grab before a play finds one. No more than four are open.
func TestHomesAndGrabsDontWaitForALocksConnection(t *testing.T) {
	ctx := t.Context()
	raw, _ := placesURL(t, "", "locks-shared")
	open := func() *sql.DB {
		db, _, err := OpenWith(ctx, Options{Driver: "postgres", URL: raw})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db, other := open(), open()
	key := func(name string, i int) string { return fmt.Sprint(raw, name, i) }
	home := func(db *sql.DB, i int) (unlock func()) {
		t.Helper()
		pause, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		unlock, err := HomeSessionLock(pause, db, key("model", i))
		if err != nil {
			t.Errorf("Home %d: %v", i, err)
		}
		return unlock
	}
	grab := func(when string) {
		t.Helper()
		pause, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		unlock, err := PersonSessionLock(pause, db, key("grab", 0))
		if err != nil {
			t.Errorf("a grab %s: %v", when, err)
			return
		}
		unlock()
	}

	// Homes alone take two connections, and the others none.
	var locks []func()
	for i := range 20 {
		if unlock := home(db, i); unlock != nil {
			locks = append(locks, unlock)
		}
	}
	if len(locks) != lockPlacesHome {
		t.Errorf("%d of 20 Homes have a lock, want %d", len(locks), lockPlacesHome)
	}
	if _, acquired, err := TryHomeSessionLock(ctx, other, key("model", 0)); acquired || err != nil {
		t.Errorf("the other server builds the same Home: %t, %v", acquired, err)
	}
	grab("beside Homes")
	for _, unlock := range locks {
		unlock()
	}

	var work []func()
	for i := range 2 {
		unlock, acquired, err := TrySessionLock(ctx, db, key("work", i))
		if err != nil || !acquired {
			t.Fatal(acquired, err)
		}
		work = append(work, unlock)
	}
	_, done, err := LockConn(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	work = append(work, done)
	var g sync.WaitGroup
	for i := range 20 {
		g.Go(func() {
			if unlock := home(db, i); unlock != nil {
				t.Error("a Home has the connection that is kept for a grab")
				unlock()
			}
		})
	}
	grab("beside work and Homes")
	g.Wait()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name='locks-shared-session-lock'`).Scan(&n); err != nil || n > 2*lockPlacesAll {
		t.Errorf("two servers have %d connections for locks, %v", n, err)
	}
	for _, free := range work {
		free()
	}
	if unlock := home(db, 0); unlock == nil {
		t.Error("the work has ended, and a Home still finds no connection")
	} else {
		unlock()
	}
}

// The names shown with a session lock are there for SessionLocked while it is
// held, and nobody waits for them.
func TestSessionLockShows(t *testing.T) {
	ctx := t.Context()
	db := OpenTest(t)
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL not configured")
	}
	id := t.Name() + strconv.FormatInt(time.Now().UnixNano(), 36)
	a, b, name, other := id+"a", id+"b", id+"name", id+"other"
	seen := func(want ...string) {
		t.Helper()
		for _, key := range []string{a, b, name, other} {
			if got, err := SessionLocked(ctx, db, []string{key}); err != nil || got != slices.Contains(want, key) {
				t.Errorf("%s: %v, %v, want %v", strings.TrimPrefix(key, id), got, err, want)
			}
		}
	}
	first, acquired, err := sessionLock(ctx, db, a, false, lockForWork, name)
	if !acquired || err != nil {
		t.Fatal(acquired, err)
	}
	seen(a, name)
	if _, acquired, err := sessionLock(ctx, db, a, false, lockForWork, other); acquired || err != nil {
		t.Fatalf("a held key: %v, %v", acquired, err)
	}
	seen(a, name) // without the key no name either
	second, acquired, err := sessionLock(ctx, db, b, false, lockForWork, name, other)
	if !acquired || err != nil {
		t.Fatalf("another key with the same name: %v, %v", acquired, err)
	}
	seen(a, b, name, other)
	first()
	seen(b, name, other)
	second()
	seen()
}

// SessionLocked sees a lock held in any session, by its key alone, and takes
// none. The keys cover both signs of their 64-bit hash.
func TestSessionLocked(t *testing.T) {
	ctx := t.Context()
	db := OpenTest(t)
	schema := t.Name() + strconv.FormatInt(time.Now().UnixNano(), 36)
	held := map[bool]bool{}
	for i := 0; len(held) < 2; i++ {
		key := schema + ":" + strconv.Itoa(i)
		held[lockHash(key) < 0] = true
		unlock, err := SessionLock(ctx, db, key)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			keys []string
			want bool
		}{{nil, false}, {[]string{schema}, false}, {[]string{key}, true}, {[]string{schema, key}, true}} {
			if got, err := SessionLocked(ctx, db, tc.keys); err != nil || got != (tc.want && DialectOf(db) == Postgres) {
				t.Errorf("%v: %v, %v", tc.keys, got, err)
			}
		}
		if unlock == nil {
			return // SQLite
		}
		unlock()
		if got, err := SessionLocked(ctx, db, []string{key}); got || err != nil {
			t.Errorf("after the unlock: %v, %v", got, err)
		}
	}
}
