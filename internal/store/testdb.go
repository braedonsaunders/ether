package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/sync/semaphore"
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

var sweepOnce sync.Once

// OpenTestPostgres creates a uniquely named schema on the server at rawURL,
// migrates it and returns a *sql.DB whose connections use it as their
// search_path. Closing the DB drops the schema.
func OpenTestPostgres(ctx context.Context, rawURL string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return nil, fmt.Errorf("store: invalid %s URL %s", TestPostgresEnv, dburl.Redact(rawURL))
	}
	sweepOnce.Do(func() { sweepTestSchemas(ctx, cfg) })
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	schema := testSchemaPrefix + strconv.FormatInt(time.Now().Unix(), 10) + "_" + hex.EncodeToString(rnd[:])
	// pg_trgm is shared by all test schemas. Its owning schema must outlive
	// each fixture, including fixtures running in other package processes.
	trigram := `DO $$ BEGIN` + fmt.Sprintf(postgresTrigramInstall, `
  CREATE SCHEMA IF NOT EXISTS ether_test_extensions;
  CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA ether_test_extensions;`) + `
EXCEPTION WHEN insufficient_privilege OR undefined_file OR feature_not_supported THEN
 NULL; -- Like production, the test database can run without pg_trgm.
END $$;`
	if err := adminExec(ctx, cfg, trigram+`CREATE SCHEMA `+schema); err != nil {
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
		return dropTestSchema(context.Background(), cfg, schema)
	}
	db = sql.OpenDB(newPGConnector(conf, drop, stdlib.OptionBeforeConnect(commits.configure)))
	// Keep the footprint small: tests that never Close their DB must not
	// exhaust the server's connections, so idle ones are reaped quickly.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(2 * time.Second)
	if err := schemaWork.Acquire(ctx, 1); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	err = preparePostgres(ctx, db, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	schemaWork.Release(1)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	postgresCatalogueCommitObservers.Store(db, commits)
	return db, nil
}

// Fresh migrations hold their DDL locks until commit, and DROP SCHEMA CASCADE
// locks the entire fixture. Budget both against the same shared lock table:
// allow two migrations or one exclusive drop in this test process.
const schemaMigrationSlots = 2

var schemaWork = semaphore.NewWeighted(schemaMigrationSlots)

func dropTestSchema(ctx context.Context, cfg *pgx.ConnConfig, schema string) error {
	// Queue outside the DDL timeout so a burst of test cleanups still drops
	// every schema. A queued drop also stops new migrations from barging in.
	if err := schemaWork.Acquire(ctx, schemaMigrationSlots); err != nil {
		return err
	}
	defer schemaWork.Release(schemaMigrationSlots)
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return adminExec(dctx, cfg, `SET lock_timeout = '5s'; DROP SCHEMA IF EXISTS `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)
}

func adminExec(ctx context.Context, cfg *pgx.ConnConfig, sql string) error {
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, sql)
	return err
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
	cutoff := time.Now().Add(-2 * time.Hour).Unix()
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
