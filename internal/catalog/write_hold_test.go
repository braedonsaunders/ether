package catalog

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

// A sync's write retries every abort until it commits; other writers give
// up after catalogWriteAttempts aborts in a row.
func TestSyncWriteRetriesEveryAbort(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("SQLite admits one writer at a time: nothing aborts")
	}
	aborts := 3 * catalogWriteAttempts
	serializationFailure := &pgconn.PgError{Code: "40001", Message: "concurrent update"}
	write := func(left *int) func(context.Context) error {
		return func(context.Context) error {
			if *left > 0 {
				*left--
				return serializationFailure
			}
			return nil
		}
	}
	left := aborts
	if err := c.retryCatalogWrite(t.Context(), write(&left)); !errors.Is(err, serializationFailure) || left != aborts-catalogWriteAttempts {
		t.Fatalf("ordinary write: %v after %d attempts, want the abort after %d", err, aborts-left, catalogWriteAttempts)
	}
	left = aborts
	if err := c.retryCatalogWrite(untilWritten(t.Context()), write(&left)); err != nil || left != 0 {
		t.Fatalf("sync write: %v with %d aborts left", err, left)
	}
}

func TestExportPopularityBatchRetriesSerializationFailure(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL serialization failure")
	}
	ctx := untilWritten(t.Context())
	title := counterMovies(1, 1, "Export")[0]
	if err := c.upsertMany(ctx, []core.Title{title}, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	// Sequence increments survive rollback, so the same UPDATE fails more
	// times than an ordinary writer would retry before finally committing.
	if _, err := c.db.ExecContext(ctx, fmt.Sprintf(`
		CREATE SEQUENCE export_write_attempts;
		CREATE FUNCTION abort_export_update() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('export_write_attempts') <= %d THEN
				RAISE SQLSTATE '40001' USING MESSAGE = 'injected export serialization failure';
			END IF;
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER abort_export_update BEFORE UPDATE OF popularity ON catalog_titles
		FOR EACH ROW EXECUTE FUNCTION abort_export_update();
	`, catalogWriteAttempts+1)); err != nil {
		t.Fatal(err)
	}
	w := &popWriter{c: c, pending: []popUpdate{{key: title.Key, pop: 123}}}
	if err := w.flush(ctx); err != nil {
		t.Fatal(err)
	}
	var got float64
	if err := c.db.QueryRowContext(ctx, `SELECT popularity FROM catalog_titles WHERE key=?`, int64(title.Key)).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 123 || w.written != 1 || len(w.pending) != 0 {
		t.Fatalf("export batch popularity=%v written=%d pending=%d", got, w.written, len(w.pending))
	}
}

// A provider budget ends the fetch, never the catalogue write that stores
// what it fetched; the context the budget was set on still ends both.
func TestProviderBudgetLeavesCatalogueWrites(t *testing.T) {
	c := newChunkTestCatalog(t)
	parent, cancelParent := context.WithCancel(t.Context())
	defer cancelParent()
	spent, stop := withProviderBudget(parent, 0)
	defer stop()
	<-spent.Done()
	if err := c.retryCatalogWrite(spent, func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Fatalf("write under a spent provider budget: %v", err)
	}
	nested, stopNested := withProviderBudget(spent, time.Hour)
	defer stopNested()
	if err := c.writeSummaryChunks(nested, summaryWriteRows+1, func(ctx context.Context, _, _ int) error {
		return ctx.Err()
	}); err != nil {
		t.Fatalf("chunked write under nested provider budgets: %v", err)
	}
	cancelParent()
	if err := c.retryCatalogWrite(spent, func(ctx context.Context) error { return ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("write after its parent ended: %v, want canceled", err)
	}
}
