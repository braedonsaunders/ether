package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// minServerVersion is PostgreSQL 14 (server_version_num).
const minServerVersion = 140000

const PostgresCatalogueCapacity = 4

var postgresCatalogueReaders sync.Map // primary *sql.DB -> catalogue *sql.DB

type postgresWorkPools struct {
	background *sql.DB
	locks      *sql.DB
}

var postgresWorkers sync.Map // primary *sql.DB -> postgresWorkPools

type backgroundDBKey struct{}

// WithBackgroundDB marks work that can queue independently of requests.
func WithBackgroundDB(ctx context.Context) context.Context {
	return WithSQLiteBackgroundWriter(context.WithValue(ctx, backgroundDBKey{}, true))
}

func WorkDB(ctx context.Context, db *sql.DB) *sql.DB {
	if marked, _ := ctx.Value(backgroundDBKey{}).(bool); marked {
		return BackgroundDB(db)
	}
	return db
}

// BackgroundDB isolates jobs that may scan large relations or wait for locks.
func BackgroundDB(db *sql.DB) *sql.DB {
	if pools, ok := postgresWorkers.Load(db); ok {
		return pools.(postgresWorkPools).background
	}
	return db
}

func postgresAuxPool(cfg *pgx.ConnConfig, name string, capacity int, opts ...stdlib.OptionOpenDB) *sql.DB {
	cfg = cfg.Copy()
	cfg.RuntimeParams["application_name"] += "-" + name
	db := sql.OpenDB(newPGConnector(cfg, nil, opts...))
	db.SetMaxOpenConns(capacity)
	db.SetMaxIdleConns(capacity)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db
}

type catalogueReadKey struct{}
type catalogueReaderPoolKey struct{}

// WithCatalogueReaderPool routes independent reads to the interactive pool
// without applying catalogue browse policies to the request.
func WithCatalogueReaderPool(ctx context.Context) context.Context {
	return context.WithValue(ctx, catalogueReaderPoolKey{}, true)
}

// WithCatalogueRead puts eligible independent reads on the bounded catalogue pool.
func WithCatalogueRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, catalogueReadKey{}, true)
}

// WithoutCatalogueRead returns detached work to the ordinary database pools.
func WithoutCatalogueRead(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, catalogueReadKey{}, false)
	ctx = context.WithValue(ctx, catalogueReaderPoolKey{}, false)
	ctx = context.WithValue(ctx, sqliteCatalogueReaderKey{}, nil)
	ctx = context.WithValue(ctx, bulkCatalogueReadKey{}, false)
	ctx = context.WithValue(ctx, catalogueReadGateKey{}, nil)
	return context.WithValue(ctx, catalogueReadLeaseKey{}, nil)
}

// CatalogueRead reports whether a read is serving an interactive catalogue page.
func CatalogueRead(ctx context.Context) bool {
	on, _ := ctx.Value(catalogueReadKey{}).(bool)
	return on
}

func CatalogueReader(ctx context.Context, db *sql.DB) *sql.DB {
	poolOnly, _ := ctx.Value(catalogueReaderPoolKey{}).(bool)
	if poolOnly || CatalogueRead(ctx) {
		if gate, ok := ctx.Value(sqliteCatalogueReaderKey{}).(*CatalogueReadGate); ok && gate.primary == db {
			return gate.db
		}
		if reader, ok := postgresCatalogueReaders.Load(db); ok {
			return reader.(*sql.DB)
		}
	}
	return WorkDB(ctx, db)
}

// migrationLockKey is the first half of the two-key transaction advisory
// lock taken while migrating ("Ethr"); the second half is a hash of the
// target schema, so nodes sharing one schema migrate once while unrelated
// schemas (test runs) do not serialise on each other.
const migrationLockKey int32 = 0x45746872

// parsePostgresConfig requires verified TLS unless the owner explicitly selects
// another mode in the connection string. pgx otherwise defaults to "prefer",
// which silently retries without encryption. A default supplied in the DSN also
// takes precedence over ambient PGSSLMODE, keeping service behavior predictable.
func parsePostgresConfig(raw string) (*pgx.ConnConfig, error) {
	if dburl.IsPostgres(raw) {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, err
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return nil, err
		}
		if q.Get("sslmode") == "" {
			q.Set("sslmode", "verify-full")
			u.RawQuery = q.Encode()
		}
		raw = u.String()
	} else {
		// pgx's keyword parser uses the last occurrence, preserving an
		// explicit owner mode while providing a secure default otherwise.
		raw = "sslmode=verify-full " + raw
	}
	return pgx.ParseConfig(raw)
}

// PostgresEndpoint returns the configured host and port without credentials.
func PostgresEndpoint(rawURL string) string {
	cfg, err := parsePostgresConfig(rawURL)
	if err != nil || strings.HasPrefix(cfg.Host, "/") {
		return ""
	}
	return net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
}

// OpenPostgresMonitor uses a separate connection so request-pool contention
// cannot be mistaken for a database outage. It opens lazily and runs no migrations.
func OpenPostgresMonitor(rawURL string) (*sql.DB, error) {
	cfg, err := parsePostgresConfig(rawURL)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection settings")
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = make(map[string]string)
	}
	cfg.RuntimeParams["application_name"] = "ether-database-monitor"
	db := sql.OpenDB(newPGConnector(cfg, nil))
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

// openPostgres connects to an owner-supplied PostgreSQL database, checks
// the server and migrates the schema under a cluster-wide lock.
//
// Checkpoints stay on the server's checkpointer process. This client does
// not issue CHECKPOINT and does not set synchronous_commit, checkpoint_timeout,
// or max_wal_size, so a request commit waits for its own WAL record and not
// for a checkpoint.
func openPostgres(ctx context.Context, rawURL string, log *slog.Logger, gate MigrationGate, progress func(Progress)) (*sql.DB, error) {
	cfg, err := parsePostgresConfig(rawURL)
	if err != nil {
		// pgx errors can echo the connection string; never surface it.
		return nil, fmt.Errorf("store: invalid postgres URL %s", dburl.Redact(rawURL))
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	if cfg.RuntimeParams["application_name"] == "" {
		cfg.RuntimeParams["application_name"] = "ether"
	}
	commits := &postgresCatalogueCommitObserver{}
	watchCommit := stdlib.OptionBeforeConnect(commits.configure)
	reader := postgresAuxPool(cfg, "catalogue", PostgresCatalogueCapacity, watchCommit)
	workers := postgresWorkPools{
		background: postgresAuxPool(cfg, "background", 4, watchCommit),
		locks:      postgresAuxPool(cfg, "session-lock", 4, watchCommit),
	}
	var db *sql.DB
	db = sql.OpenDB(newPGConnector(cfg, func() error {
		postgresCatalogueReaders.Delete(db)
		postgresWorkers.Delete(db)
		postgresCatalogueCommitObservers.Delete(db)
		return errors.Join(reader.Close(), workers.background.Close(), workers.locks.Close())
	}, watchCommit))
	db.SetMaxOpenConns(16 - PostgresCatalogueCapacity)
	db.SetMaxIdleConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := preparePostgres(ctx, db, log.With("database", dburl.Redact(rawURL)), gate, progress); err != nil {
		db.Close()
		return nil, err
	}
	postgresCatalogueReaders.Store(db, reader)
	postgresWorkers.Store(db, workers)
	postgresCatalogueCommitObservers.Store(db, commits)
	return db, nil
}

// preparePostgres verifies the server and applies migrations.
func preparePostgres(ctx context.Context, db *sql.DB, log *slog.Logger, gate MigrationGate, progress func(Progress)) error {
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("store: connect to postgres: %w", err)
	}
	if err := checkPostgresServer(ctx, db, log); err != nil {
		return err
	}
	if err := migratePostgresWithLog(ctx, db, log, gate, progress); err != nil {
		return err
	}
	warnSchemaAhead(ctx, db, log, "")
	return nil
}

// checkPostgresServer requires PostgreSQL 14+ and warns when the database
// collation would order text differently from SQLite's byte order.
func checkPostgresServer(ctx context.Context, db *sql.DB, log *slog.Logger) error {
	var num string
	if err := db.QueryRowContext(ctx, `SHOW server_version_num`).Scan(&num); err != nil {
		return fmt.Errorf("store: read postgres version: %w", err)
	}
	v, _ := strconv.Atoi(strings.TrimSpace(num))
	if v < minServerVersion {
		return fmt.Errorf("store: PostgreSQL %s is too old; Ether requires 14 or newer", num)
	}
	var collate string
	if err := db.QueryRowContext(ctx, `SELECT datcollate FROM pg_database WHERE datname = current_database()`).Scan(&collate); err != nil {
		log.Warn("store: could not read database collation", "err", err)
		return nil
	}
	if !byteOrderCollation(collate) {
		log.Warn("store: PostgreSQL database collation is not C; text ordering will differ from standalone servers. Create the database with LC_COLLATE 'C' (or the builtin C.UTF-8 locale).", "collation", collate)
	}
	return nil
}

func byteOrderCollation(c string) bool {
	switch strings.ToUpper(strings.TrimSpace(c)) {
	case "C", "POSIX", "C.UTF-8", "C.UTF8":
		return true
	}
	return false
}

// migratePostgres applies all pending migrations in one transaction holding
// a transaction-scoped advisory lock, so concurrently starting nodes
// migrate exactly once and a failed migration leaves nothing half-applied.
// gate, when set, is consulted under the lock before anything is applied.
func migratePostgres(ctx context.Context, db *sql.DB, gate MigrationGate, progress func(Progress)) error {
	return migratePostgresWithLog(ctx, db, nil, gate, progress)
}

func migratePostgresWithLog(ctx context.Context, db *sql.DB, log *slog.Logger, gate MigrationGate, progress func(Progress)) error {
	if log == nil {
		log = storeLog()
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(current_schema()))`, migrationLockKey); err != nil {
		return fmt.Errorf("store: migration lock: %w", err)
	}
	if _, err := tx.ExecContext(ctx, TranslateDDL(createMigrationsTable)); err != nil {
		return err
	}
	applied := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT component, version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			rows.Close()
			return err
		}
		applied[c+"/"+strconv.Itoa(v)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if gate != nil {
		var pending []string
		for _, m := range pendingFor(ctx) {
			if key := m.component + "/" + strconv.Itoa(m.version); !applied[key] {
				pending = append(pending, key)
			}
		}
		if len(pending) > 0 {
			if err := gate(ctx, tx, pending); err != nil {
				return err
			}
		}
	}
	steps, chunked := splitPostgresChunkMigrations(pendingFor(ctx))
	if len(chunked) > 0 {
		if _, err := tx.ExecContext(ctx, createMigrationProgress); err != nil {
			return err
		}
	}
	deferIndexes, _ := ctx.Value(deferPostgresIndexesKey{}).(bool)
	if deferIndexes && len(applied) != 0 {
		// Fresh schemas have no populated tables to index.
		steps = slices.DeleteFunc(steps, func(m migration) bool { return len(deferredPostgresIndexes(m)) != 0 })
		chunked = nil
	}
	seeded := map[string]bool{}
	total, done := 0, 0
	for _, m := range steps {
		if !applied[m.component+"/"+strconv.Itoa(m.version)] {
			total++
		}
	}
	if total > 0 {
		if err := tunePostgresUpgrade(ctx, tx); err != nil {
			return err
		}
	}
	for _, m := range steps {
		key := m.component + "/" + strconv.Itoa(m.version)
		if applied[key] {
			continue
		}
		report(progress, Progress{Stage: StageMigrate, Name: fmt.Sprintf("%s/%d", m.component, m.version), Done: done, Total: total})
		debug := debuggate.Enabled(ctx, log)
		var stepStart time.Time
		if debug {
			log.Debug("store: applying migration", "dialect", "postgres", "component", m.component, "version", m.version, "step", done+1, "total", total)
			stepStart = time.Now()
		}
		done++
		for _, match := range reSeedInsert.FindAllStringSubmatch(m.sqlFor(Postgres), -1) {
			seeded[match[1]] = true
			seeded[strings.ToLower(match[1])] = true // PostgreSQL folds unquoted identifiers.
		}
		// No arguments: pgx sends this over the simple query protocol, which
		// accepts several ;-separated statements in one round trip.
		// sqliteApply is not called on PostgreSQL; pgApply, when bound, runs
		// instead of the SQL. sqlFor returns the RegisterDialect override when
		// one exists (auth/4 drops NOT NULL).
		if m.pgApply != nil {
			if err := m.pgApply(ctx, tx); err != nil {
				return fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
			}
		} else if _, err := tx.ExecContext(ctx, m.sqlFor(Postgres)); err != nil {
			return fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, ?)`, m.component, m.version); err != nil {
			return err
		}
		applied[key] = true
		if debug {
			log.Debug("store: applied migration", "dialect", "postgres", "component", m.component, "version", m.version, "duration", time.Since(stepStart))
		}
	}
	if len(seeded) > 0 {
		if err := advanceIdentities(ctx, tx, seeded); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return finishPostgresChunkMigrations(ctx, db, gate, chunked)
}

// tunePostgresUpgrade asks the server to check the client connection during
// long statements of the upgrade transaction, so that stopping Ether ends
// the upgrade promptly (it rolls back) instead of after the statement in
// progress, which can run for many minutes and holds its locks meanwhile.
// Servers whose platform lacks the check upgrade without it.
func tunePostgresUpgrade(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT upgrade_connection_check`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('client_connection_check_interval', '5s', true)`); err != nil {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT upgrade_connection_check`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT upgrade_connection_check`)
	return err
}
