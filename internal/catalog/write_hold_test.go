package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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

// A turn that writes popularities ends when its time is up and keeps what it has
// stored. One that was rolled back for a save is followed by one half as large.
func TestExportPopularityTurnsKeepWhatTheyStored(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL's writers don't queue behind each other")
	}
	ctx := t.Context()
	titles := counterMovies(1, 40, "Export")
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true}); err != nil {
		t.Fatal(err)
	}
	stored := func() (n int) {
		t.Helper()
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE popularity>1000`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var clock time.Time
	step := syncWriteHold / 5
	w := &popWriter{c: c, limit: 40, now: func() time.Time { clock = clock.Add(step); return clock }}
	fill := func(pop float64) {
		w.pending = w.pending[:0]
		for i, title := range titles {
			w.pending = append(w.pending, popUpdate{key: title.Key, pop: pop + float64(i)})
		}
	}
	// Each look at the clock is a fifth of a turn later: five titles fit in one.
	fill(2000)
	if err := w.write(ctx); err != nil {
		t.Fatal(err)
	}
	if stored() != 5 || len(w.pending) != 35 || w.pending[0].key != titles[5].Key || w.written != 5 {
		t.Fatalf("a turn stored %d titles and left %d", stored(), len(w.pending))
	}
	if err := w.flush(ctx); err != nil || stored() != 40 || len(w.pending) != 0 || w.written != 40 {
		t.Fatalf("all turns stored %d titles, left %d, %v", stored(), len(w.pending), err)
	}

	// Two runs are rolled back, as for a waiting save.
	step, w.limit = 0, 40
	fill(3000)
	var sizes []int
	w.run = func(ctx context.Context, write func(context.Context, *sql.Tx) error) error {
		for run := range 3 {
			tx, err := c.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if err := write(ctx, tx); err != nil {
				tx.Rollback()
				return err
			}
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE popularity>=3000`).Scan(&n); err != nil {
				tx.Rollback()
				return err
			}
			sizes = append(sizes, n)
			if run == 2 {
				return tx.Commit()
			}
			tx.Rollback()
		}
		return nil
	}
	if err := w.write(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sizes, []int{40, 20, 10}) || len(w.pending) != 30 || w.pending[0].key != titles[10].Key {
		t.Fatalf("the runs of a turn took %v titles, %d are left", sizes, len(w.pending))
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
	if err := c.writeSummaryChunks(nested, summaryWriteRows+1, nil, func(ctx context.Context, _, _ int) error {
		return ctx.Err()
	}); err != nil {
		t.Fatalf("chunked write under nested provider budgets: %v", err)
	}
	cancelParent()
	if err := c.retryCatalogWrite(spent, func(ctx context.Context) error { return ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("write after its parent ended: %v, want canceled", err)
	}
}

// writeTitlesOn writes titles on a disk that needs so long for each, and returns
// how many each transaction took.
func writeTitlesOn(t *testing.T, c *Catalog, ctx context.Context, perTitle time.Duration, count int) (sizes []int) {
	t.Helper()
	if err := c.writeSummaryChunks(ctx, count, nil, func(ctx context.Context, start, end int) error {
		sizes = append(sizes, end-start)
		*ctx.Value(writeHeldKey{}).(*time.Duration) += time.Duration(end-start) * perTitle
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range sizes {
		total += n
	}
	if total != count {
		t.Fatalf("wrote %d of %d titles", total, count)
	}
	return sizes
}

// A chunk is measured by time. A title that takes seconds is written alone, by
// the next writer too, and the chunks grow again on a quick disk.
func TestCatalogueChunksFitTheDisk(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL has no single writer")
	}
	sync, page := store.WithBackgroundDB(t.Context()), store.WithSQLiteWriterTurn(t.Context())
	for _, step := range []struct {
		name     string
		ctx      context.Context
		perTitle time.Duration
		count    int
		want     string
	}{
		{"a sync on a quick disk", sync, time.Millisecond, 40, "[16 16 8]"},
		{"a page's refresh on a quick disk", page, time.Millisecond, 70, "[64 6]"},
		{"a page's refresh on a slow disk", page, 3 * time.Second, 20, "[20]"},
		{"the next one", page, 3 * time.Second, 3, "[1 1 1]"},
		{"and the sync", sync, 3 * time.Second, 3, "[1 1 1]"},
		{"the disk is quick again", sync, time.Millisecond, 60, "[1 2 4 8 16 16 13]"},
		{"for all", page, time.Millisecond, 200, "[32 64 64 40]"},
	} {
		if got := fmt.Sprint(writeTitlesOn(t, c, step.ctx, step.perTitle, step.count)); got != step.want {
			t.Errorf("%s: chunks of %v, want %s", step.name, got, step.want)
		}
	}
}
