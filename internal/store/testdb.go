package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// TestPostgresEnv names the environment variable that points package tests
// at a PostgreSQL server instead of in-memory SQLite, e.g.
//
//	ETHER_TEST_POSTGRES='postgres://ether:ether@127.0.0.1:5432/ether?sslmode=disable' go test ./...
//
// Each test database is a fresh, randomly named schema that is dropped when
// the *sql.DB is closed.
const TestPostgresEnv = "ETHER_TEST_POSTGRES"

// testSchemaPrefix marks throwaway schemas; the name embeds the creation
// time so abandoned schemas (a test that never closed its DB, a killed run)
// can be swept later.
const testSchemaPrefix = "ether_test_"

// memoryDSN opens a private in-memory SQLite database.
const memoryDSN = "file::memory:?_pragma=foreign_keys(1)"

// OpenMemory is a migrated, empty database for tests: in-memory SQLite (a
// single connection), or a fresh PostgreSQL schema when TestPostgresEnv is
// set. The SQLite database is a copy of the process's migrated image (see
// migratedImage), so a package of tests migrates once.
func OpenMemory(ctx context.Context) (*sql.DB, error) {
	if u := os.Getenv(TestPostgresEnv); u != "" {
		return OpenTestPostgres(ctx, u)
	}
	image, err := migratedImage(ctx, nil)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite-cached", memoryDSN)
	if err != nil {
		return nil, err
	}
	// The database lives in this one connection; a second would be a
	// different, empty database.
	db.SetMaxOpenConns(1)
	if err := withSQLiteConn(ctx, db, func(c sqliteImage) error { return c.Deserialize(image) }); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: load migrated test database: %w", err)
	}
	return db, nil
}

// OpenMemoryFixture limits fresh PostgreSQL fixture DDL to the selected
// components and their connected migration dependencies. Including both
// directions keeps triggers and foreign keys installed by other components
// on tables in the fixture. SQLite continues to copy its full migrated image.
func OpenMemoryFixture(ctx context.Context, selectComponent func(string) bool) (*sql.DB, error) {
	rawURL := os.Getenv(TestPostgresEnv)
	if rawURL == "" {
		return OpenMemory(ctx)
	}
	steps := registered()
	registeredComponents := make(map[string]bool)
	selected := make(map[string]bool)
	var queue []string
	for _, m := range steps {
		if registeredComponents[m.component] {
			continue
		}
		registeredComponents[m.component] = true
		if selectComponent(m.component) {
			selected[m.component] = true
			queue = append(queue, m.component)
		}
	}
	if len(queue) == 0 {
		return nil, errors.New("store: no migrations selected for test fixture")
	}

	neighbors := make(map[string][]string)
	regMu.Lock()
	for component, requirements := range dependencies {
		if !registeredComponents[component] {
			continue
		}
		for requirement := range requirements {
			if registeredComponents[requirement] {
				neighbors[component] = append(neighbors[component], requirement)
				neighbors[requirement] = append(neighbors[requirement], component)
			}
		}
	}
	regMu.Unlock()
	for i := 0; i < len(queue); i++ {
		for _, component := range neighbors[queue[i]] {
			if !selected[component] {
				selected[component] = true
				queue = append(queue, component)
			}
		}
	}

	ceiling := make(map[string]int)
	for component := range registeredComponents {
		if !selected[component] {
			// Component versions start at 1.
			ceiling[component] = 0
		}
	}
	return OpenTestPostgres(WithMigrationCeiling(ctx, ceiling), rawURL)
}

// TB is the part of testing.TB that OpenTest uses.
type TB interface {
	Helper()
	Fatalf(format string, args ...any)
	Cleanup(func())
}

// SimulateRestoreCrash makes a PostgreSQL logical restore that fails leave
// its unfinished-restore record behind, as a crash part way would, instead
// of resetting the target at once. It lasts until stop is called or the
// test ends; tests using it must not run in parallel with other restores.
func SimulateRestoreCrash(t TB) (stop func()) {
	restoreCrashForTest.Store(true)
	stop = func() { restoreCrashForTest.Store(false) }
	t.Cleanup(stop)
	return stop
}

// OpenTest is OpenMemory for a test: it fails the test on error and closes
// (on PostgreSQL: drops) the database when the test ends.
func OpenTest(t TB) *sql.DB {
	t.Helper()
	db, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatalf("store: open test database: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			slog.Default().Warn("close test database", "err", err)
		}
	})
	return db
}

// SQLiteStatementRetentionCheck captures the sole cached statement for query
// in a single-connection SQLite test store. Call the returned check after
// each workload to verify that the same statement is still in the cache.
func SQLiteStatementRetentionCheck(ctx context.Context, t TB, db *sql.DB, query string) func() {
	t.Helper()
	cached := func() driver.Stmt {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("checkout for statement cache check: %v", err)
		}
		defer conn.Close()
		var stmt driver.Stmt
		err = conn.Raw(func(raw any) error {
			checkout, ok := raw.(*stmtConn)
			if !ok {
				return fmt.Errorf("expected a cached SQLite connection, got %T", raw)
			}
			c, err := checkout.native(ctx)
			if err != nil {
				return err
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			list := c.free[query]
			if len(list) != 1 {
				return fmt.Errorf("expected one cached statement, found %d", len(list))
			}
			stmt = list[0]
			return nil
		})
		if err != nil {
			t.Fatalf("inspect statement cache: %v", err)
		}
		return stmt
	}
	initial := cached()
	return func() {
		t.Helper()
		if cached() != initial {
			t.Fatalf("cached statement was replaced during the workload")
		}
	}
}

var sweepOnce sync.Once

// testProcessStart dates the throwaway schemas and databases. A synctest bubble
// has a clock of its own that begins in the year 2000: a schema named by it
// looked stale to every other test program, which dropped it while it was used.
var testProcessStart = time.Now()

// testTrigramInstall installs pg_trgm for every test schema of a database.
// Its owning schema must outlive each fixture, including fixtures running in
// other package processes: an extension belongs to the database, so whichever
// schema created it first would hold the operator class every other schema's
// trigram indexes name, and dropping that schema would take them with it.
var testTrigramInstall = `DO $$ BEGIN` + fmt.Sprintf(postgresTrigramInstall, `
  CREATE SCHEMA IF NOT EXISTS ether_test_extensions;
  CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA ether_test_extensions;`) + `
EXCEPTION WHEN insufficient_privilege OR undefined_file OR feature_not_supported THEN
 NULL; -- Like production, the test database can run without pg_trgm.
END $$;`

// InstallTestPostgresExtensions installs pg_trgm on the server at rawURL the
// way OpenTestPostgres does, for a test that creates its own schemas: call it
// before migrating any of them, so none of them owns the extension.
func InstallTestPostgresExtensions(ctx context.Context, rawURL string) error {
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return fmt.Errorf("store: invalid %s URL %s", TestPostgresEnv, dburl.Redact(rawURL))
	}
	return adminExec(ctx, cfg, testTrigramInstall)
}

// OpenMemoryOwnDatabase is OpenMemory, except that on PostgreSQL the schema
// is in a database of its own, created for it and dropped when the *sql.DB
// is closed. Advisory locks belong to a database, so the database-wide lock
// of the index-build session (TryPostgresIndexBuild) is never held by
// another test's build, of this package or another running at the same
// time: a test whose outcome depends on taking that session uses this.
func OpenMemoryOwnDatabase(ctx context.Context) (*sql.DB, error) {
	rawURL := os.Getenv(TestPostgresEnv)
	if rawURL == "" {
		return OpenMemory(ctx)
	}
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return nil, fmt.Errorf("store: invalid %s URL %s", TestPostgresEnv, dburl.Redact(rawURL))
	}
	sweepOnce.Do(func() { sweepTestSchemas(ctx, cfg) })
	sweepDatabasesOnce.Do(func() { sweepTestDatabases(ctx, cfg) })
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	name := testDatabasePrefix + strconv.FormatInt(testProcessStart.Unix(), 10) + "_" + hex.EncodeToString(rnd[:])
	if err := adminExec(ctx, cfg, `CREATE DATABASE `+name); err != nil {
		return nil, fmt.Errorf("store: create test database: %w", err)
	}
	own := cfg.Copy()
	own.Database = name
	drop := func() error { return dropTestDatabase(context.Background(), cfg, name) }
	db, err := openTestPostgres(ctx, own, drop)
	if err != nil {
		return nil, errors.Join(err, drop())
	}
	return db, nil
}

// testDatabasePrefix marks throwaway databases (OpenMemoryOwnDatabase), with
// the creation time in the name as for schemas.
const testDatabasePrefix = "ether_testdb_"

var sweepDatabasesOnce sync.Once

func dropTestDatabase(ctx context.Context, cfg *pgx.ConnConfig, name string) error {
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return adminExec(dctx, cfg, `DROP DATABASE IF EXISTS `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`)
}

// sweepTestDatabases drops throwaway databases older than two hours.
func sweepTestDatabases(ctx context.Context, cfg *pgx.ConnConfig) {
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		return
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT datname FROM pg_database WHERE datname LIKE 'ether\_testdb\_%'`)
	if err != nil {
		return
	}
	var stale []string
	cutoff := testProcessStart.Add(-2 * time.Hour).Unix()
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			continue
		}
		ts, _, _ := strings.Cut(strings.TrimPrefix(name, testDatabasePrefix), "_")
		if n, err := strconv.ParseInt(ts, 10, 64); err == nil && n < cutoff {
			stale = append(stale, name)
		}
	}
	rows.Close()
	for _, name := range stale {
		if err := dropTestDatabase(ctx, cfg, name); err != nil {
			slog.Default().Warn("drop stale test database", "database", name, "err", err)
		}
	}
}

// OpenTestPostgres creates a uniquely named schema on the server at rawURL,
// migrates it and returns a *sql.DB whose connections use it as their
// search_path. Closing the DB drops the schema.
func OpenTestPostgres(ctx context.Context, rawURL string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return nil, fmt.Errorf("store: invalid %s URL %s", TestPostgresEnv, dburl.Redact(rawURL))
	}
	sweepOnce.Do(func() { sweepTestSchemas(ctx, cfg) })
	return openTestPostgres(ctx, cfg, nil)
}

// openTestPostgres is OpenTestPostgres for cfg; dropped, when set, runs
// after the schema is dropped.
func openTestPostgres(ctx context.Context, cfg *pgx.ConnConfig, dropped func() error) (*sql.DB, error) {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	schema := testSchemaPrefix + strconv.FormatInt(testProcessStart.Unix(), 10) + "_" + hex.EncodeToString(rnd[:])
	if err := adminExec(ctx, cfg, testTrigramInstall+`CREATE SCHEMA `+schema); err != nil {
		return nil, fmt.Errorf("store: create test schema: %w", err)
	}
	conf := cfg.Copy()
	if conf.RuntimeParams == nil {
		conf.RuntimeParams = map[string]string{}
	}
	conf.RuntimeParams["search_path"] = schema
	conf.RuntimeParams["application_name"] = "ether-test"
	commits := &postgresCatalogueCommitObserver{}
	var db *sql.DB
	drop := func() error {
		postgresCatalogueCommitObservers.Delete(db)
		err := dropTestSchema(context.Background(), cfg, schema)
		if dropped != nil {
			err = errors.Join(err, dropped())
		}
		return err
	}
	connector := newPGConnector(conf, drop, stdlib.OptionBeforeConnect(commits.configure))
	commits.readMode = connector.readMode
	db = sql.OpenDB(connector)
	// Keep the footprint small: tests that never Close their DB must not
	// exhaust the server's connections, so idle ones are reaped quickly.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(2 * time.Second)
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	release, err := schemaWork.migration(ctx, cfg)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	err = preparePostgres(ctx, db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	release()
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	postgresCatalogueCommitObservers.Store(db, commits)
	return db, nil
}

// A PostgreSQL server has one lock table for all its sessions, with room for some 14000
// locks as it comes. Setting up a test's schema holds up to 3600 at once, and dropping a
// whole schema in one statement took 9500. Test programs of several packages run beside each
// other on one server, so the budget is the server's: two set-ups at a time, and a drop goes
// in small parts (dropTestSchema).
const (
	schemaMigrationSlots = 2
	schemaSlotKey        = 0x6574687273657400 // advisory lock of the first slot
)

var schemaWork schemaSlots

// schemaSlots is this program's part of that budget. Each slot is a mutex, not a
// channel-based semaphore: a test inside a synctest bubble opens and drops its fixture
// inside the bubble, and waiting there on a channel made in the bubble is
// durably blocked, so waiting for another test's migration or drop (which
// the bubble cannot see) would read as a deadlock of the bubble. A goroutine
// waiting for a mutex is never durably blocked.
type schemaSlots struct {
	slot [schemaMigrationSlots]sync.Mutex
	next atomic.Uint32
	drop sync.Mutex
}

// migration takes one slot, a free one if there is one, here and on the server.
func (s *schemaSlots) migration(ctx context.Context, cfg *pgx.ConnConfig) (release func(), err error) {
	mine := s.free()
	if mine == nil {
		mine = &s.slot[s.next.Add(1)%schemaMigrationSlots]
		mine.Lock()
	}
	server, err := serverSchemaSlot(ctx, cfg)
	if err != nil {
		mine.Unlock()
		return nil, err
	}
	return func() { server(); mine.Unlock() }, nil
}

func (s *schemaSlots) free() *sync.Mutex {
	for i := range s.slot {
		if s.slot[i].TryLock() {
			return &s.slot[i]
		}
	}
	return nil
}

// serverSchemaSlot takes a slot that no other test program on the server has. It belongs to
// the database of TestPostgresEnv, also for a test with one of its own, and ends with its
// connection. It asks again and again instead of waiting for the lock: some tests look for
// sessions that wait for an advisory lock. The server does the sleeping, so that the clock
// of a synctest bubble stands still.
func serverSchemaSlot(ctx context.Context, cfg *pgx.ConnConfig) (release func(), err error) {
	if shared, err := pgx.ParseConfig(os.Getenv(TestPostgresEnv)); err == nil && shared.Host == cfg.Host && shared.Port == cfg.Port {
		cfg = shared
	}
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		return nil, err
	}
	release = func() { _ = conn.Close(context.Background()) }
	for {
		for i := range int64(schemaMigrationSlots) {
			var got bool
			if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, schemaSlotKey+i).Scan(&got); err != nil {
				release()
				return nil, fmt.Errorf("store: wait to set up a test schema: %w", err)
			}
			if got {
				return release, nil
			}
		}
		if _, err := conn.Exec(ctx, `SELECT pg_sleep(0.05)`); err != nil {
			release()
			return nil, fmt.Errorf("store: wait to set up a test schema: %w", err)
		}
	}
}

// dropTablesInParts drops a schema's tables, a few in each transaction.
const dropTablesInParts = `DO $$ DECLARE part text; BEGIN
 LOOP
  SELECT string_agg(format('%%I.%%I', n.nspname, c.relname), ',') INTO part FROM (
   SELECT relname, relnamespace FROM pg_class WHERE relkind IN ('r','p') AND relnamespace=to_regnamespace(%s) ORDER BY oid DESC LIMIT 20
  ) c JOIN pg_namespace n ON n.oid=c.relnamespace;
  EXIT WHEN part IS NULL;
  EXECUTE 'DROP TABLE IF EXISTS ' || part || ' CASCADE';
  COMMIT;
 END LOOP;
END $$`

func dropTestSchema(ctx context.Context, cfg *pgx.ConnConfig, schema string) error {
	// Queue outside the DDL timeout so a burst of test cleanups still drops
	// every schema.
	if err := ctx.Err(); err != nil {
		return err
	}
	schemaWork.drop.Lock()
	defer schemaWork.drop.Unlock()
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	name := pgx.Identifier{schema}.Sanitize()
	return adminExec(dctx, cfg, `SET lock_timeout = '5s'`,
		fmt.Sprintf(dropTablesInParts, "'"+strings.ReplaceAll(name, "'", "''")+"'"),
		`DROP SCHEMA IF EXISTS `+name+` CASCADE`)
}

// adminExec runs statements one after the other on a connection of their own.
func adminExec(ctx context.Context, cfg *pgx.ConnConfig, statements ...string) error {
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	for _, statement := range statements {
		if _, err := conn.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// sweepTestSchemas drops throwaway schemas older than two hours.
func sweepTestSchemas(ctx context.Context, cfg *pgx.ConnConfig) {
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		return
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT nspname FROM pg_namespace WHERE nspname LIKE 'ether\_test\_%'`)
	if err != nil {
		return
	}
	var stale []string
	cutoff := testProcessStart.Add(-2 * time.Hour).Unix()
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			continue
		}
		ts, _, _ := strings.Cut(strings.TrimPrefix(name, testSchemaPrefix), "_")
		if n, err := strconv.ParseInt(ts, 10, 64); err == nil && n < cutoff {
			stale = append(stale, name)
		}
	}
	if err := rows.Err(); err != nil {
		slog.Default().Warn("sweep test schemas", "err", err)
	}
	rows.Close()
	for _, name := range stale {
		if err := dropTestSchema(ctx, cfg, name); err != nil {
			slog.Default().Warn("drop stale test schema", "schema", name, "err", err)
		}
	}
}

// NewTestPostgresTarget creates an empty, unmigrated schema on the server
// named by TestPostgresEnv and returns a URL whose connections use it (a
// database move's target). The schema is dropped when the test ends. It
// reports false when no server is configured.
func NewTestPostgresTarget(t TB) (string, bool) {
	t.Helper()
	raw := os.Getenv(TestPostgresEnv)
	if raw == "" {
		return "", false
	}
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		t.Fatalf("store: invalid %s URL %s", TestPostgresEnv, dburl.Redact(raw))
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	schema := testSchemaPrefix + strconv.FormatInt(testProcessStart.Unix(), 10) + "_" + hex.EncodeToString(rnd[:])
	if err := adminExec(ctx, cfg, testTrigramInstall+`CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("store: create test schema: %v", err)
	}
	t.Cleanup(func() { _ = dropTestSchema(context.Background(), cfg, schema) })
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("store: invalid %s URL", TestPostgresEnv)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String(), true
}

// UseTestConnections runs a statement on every open connection to db's SQLite file, in
// all its pools. After a change of the schema that is when each reads the whole schema
// again, and a test that asks for pages doesn't want to wait for it there.
func UseTestConnections(t TB, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return
	}
	var held []*sql.Conn
	defer func() {
		for _, conn := range held {
			_ = conn.Close()
		}
	}()
	sqlitePools.Range(func(key, value any) bool {
		conns, pool := value.(*sqliteConns), key.(weak.Pointer[sql.DB]).Value()
		if conns.gate != gate || pool == nil || conns.isClosed() {
			return true
		}
		// One that is just being opened is not idle yet, and may have read the old schema.
		conns.mu.Lock()
		for len(conns.opening) > 0 {
			conns.mu.Unlock()
			time.Sleep(time.Millisecond)
			conns.mu.Lock()
		}
		idle := len(conns.idle)
		conns.mu.Unlock()
		for range idle {
			conn, err := pool.Conn(ctx)
			if err != nil {
				t.Fatalf("use every connection: %v", err)
			}
			held = append(held, conn)
			var n int
			if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema`).Scan(&n); err != nil {
				t.Fatalf("use every connection: %v", err)
			}
		}
		return true
	})
}
