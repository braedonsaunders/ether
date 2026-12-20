package catalog

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	summaryWriteRows = 64
	detailWriteRows  = 2
	seasonWriteRows  = 8
	tallyWriteRows   = 2000
	facetWriteRows   = 100
)

func (c *Catalog) runWriteChunk(ctx context.Context, write func(context.Context, *sql.Tx) error) error {
	return c.runWriteChunkWithOptions(ctx, nil, write)
}

func (c *Catalog) runWriteChunkWithOptions(ctx context.Context, opts *sql.TxOptions, write func(context.Context, *sql.Tx) error) error {
	return c.retryCatalogWrite(ctx, func(ctx context.Context) error {
		return c.tryWriteChunk(ctx, opts, write)
	})
}

// A deadlock or serialization failure aborts the transaction. Retry only
// those definite rollbacks since the outcome of a connection failure during
// commit may be unknown.
func (c *Catalog) retryCatalogWrite(ctx context.Context, write func(context.Context) error) error {
	if store.DialectOf(c.db) != store.Postgres {
		return write(ctx)
	}
	err := write(ctx)
	if !catalogTransactionAborted(err) {
		return err
	}
	// Bound retry time for callers without their own deadline. The first
	// attempt retains the caller's budget, including long bulk imports.
	retry, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	retryErr := store.RetryWrite(retry, 10*time.Second, func(attempt context.Context) error {
		for {
			err = write(attempt)
			if !errors.Is(err, errAliasLockScopeChanged) || attempt.Err() != nil {
				break
			}
		}
		if catalogTransactionAborted(err) {
			return err
		}
		return nil
	})
	if retryErr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func catalogTransactionAborted(err error) bool {
	if errors.Is(err, errAliasLockScopeChanged) {
		return true
	}
	var pgErr interface{ SQLState() string }
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.SQLState() {
	case "40001", "40P01":
		return true
	default:
		return false
	}
}

func (c *Catalog) tryWriteChunk(ctx context.Context, opts *sql.TxOptions, write func(context.Context, *sql.Tx) error) error {
	tx, err := store.WorkDB(ctx, c.db).BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := write(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (c *Catalog) writeSummaryChunks(ctx context.Context, count int, write func(start, end int) error) error {
	for start := 0; start < count; start += summaryWriteRows {
		if count > 1 {
			if err := store.WaitWALBudget(ctx, c.db); err != nil {
				return err
			}
		}
		if err := write(start, min(start+summaryWriteRows, count)); err != nil {
			return err
		}
	}
	return nil
}
