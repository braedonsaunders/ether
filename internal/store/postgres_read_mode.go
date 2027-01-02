package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
)

// pgReadMode is shared by the request and worker pools of one store.
type pgReadMode struct {
	serial atomic.Bool
	log    *slog.Logger
}

func (m *pgReadMode) disableParallelReads(ctx context.Context, err error) bool {
	if m == nil || !postgresSharedMemory(err, false) {
		return false
	}
	if !m.serial.Swap(true) {
		log := m.log
		if log == nil {
			log = slog.Default()
		}
		log.WarnContext(ctx, "PostgreSQL ran out of shared memory; using serial queries until restart")
	}
	return true
}

func (c *pgConn) applyReadMode(ctx context.Context) error {
	if c.serial || c.readMode == nil || !c.readMode.serial.Load() {
		return nil
	}
	conn := c.inner.Conn()
	if conn.PgConn().TxStatus() != 'I' {
		return nil
	}
	// A prepared statement can have a cached parallel plan. Discard plans
	// without releasing prepared statements or other session resources.
	if _, err := conn.Exec(ctx, `SET max_parallel_workers_per_gather = 0; DISCARD PLANS`); err != nil {
		return err
	}
	c.serial = true
	return nil
}

// retryablePostgresRead is for Ether's own SQL, never arbitrary SQL. A
// failed standalone statement rolls its database work back. Exclude batches,
// writes and session operations, including Ether's locking and maintenance
// calls that use SELECT merely to return a value.
func retryablePostgresRead(ctx context.Context, query string) bool {
	if ctx.Err() != nil {
		return false
	}
	if classifySQL(query, true) != readsRows {
		return false
	}
	tokens := sqlTokens{rest: query, postgres: true}
	hasSource := false
	for token := tokens.next(); token != ""; token = tokens.next() {
		token = strings.ToLower(strings.Trim(token, `"`))
		switch token {
		case ";":
			return hasSource && tokens.next() == ""
		case "from":
			hasSource = true
		case "into", "update", "share", "nextval", "setval", "set_config", "pg_notify", "pg_cancel_backend",
			"pg_terminate_backend", "pg_reload_conf", "pg_logical_emit_message", "pg_switch_wal",
			"lo_import", "lo_export", "dblink", "dblink_exec", "catalog_queue_commit",
			"collections_release_fold", "catalog_tally_unaired_restage", "catalog_show_aired_refresh",
			"catalog_fold_section_hub_revisions", "catalog_fold_episode_library":
			return false
		}
		if strings.HasPrefix(token, "pg_advisory_") || strings.HasPrefix(token, "pg_try_advisory_") {
			return false
		}
	}
	return hasSource
}

func (c *pgConn) query(ctx context.Context, query string, args []driver.NamedValue, run func() (driver.Rows, error)) (driver.Rows, error) {
	if err := c.applyReadMode(ctx); err != nil {
		return nil, err
	}
	idle := c.inner.Conn().PgConn().TxStatus() == 'I'
	rows, err := measurePGQuery(ctx, c.domain, query, args, run)
	// pgx preloads the first row before handing a Rows to database/sql.
	// Once it hands over Rows the consumer owns the stream, including errors.
	if err == nil || !c.readMode.disableParallelReads(ctx, err) || c.serial || !idle || !retryablePostgresRead(ctx, query) {
		return rows, err
	}
	if serialErr := c.applyReadMode(ctx); serialErr != nil {
		return nil, errors.Join(err, serialErr)
	}
	return measurePGQuery(ctx, c.domain, query, args, run)
}

func (c *pgConn) exec(ctx context.Context, query string, args []driver.NamedValue, run func() (driver.Result, error)) (driver.Result, error) {
	if err := c.applyReadMode(ctx); err != nil {
		return nil, err
	}
	return measurePGExec(ctx, c.domain, query, args, run)
}
