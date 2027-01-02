package catalog

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func newSeriesList(n int) []core.Title {
	titles := make([]core.Title, n)
	for i := range titles {
		id := int64(700_000 + i)
		titles[i] = core.Title{
			Key: core.ShowKey(id), Type: core.TypeShow, IDs: core.IDs{TMDB: id},
			Title: fmt.Sprintf("Series %d", i), Genres: []string{"Drama", "Comedy"}, Year: 2020,
			Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		}
	}
	return titles
}

// A transaction that stored a whole list held three advisory locks for each new series.
// With PostgreSQL's own settings the server has room for some ten thousand of them, and a
// list of 5000 series failed with "out of shared memory".
func TestPostgresListHoldsFewLocks(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL's table of locks")
	}
	ctx, titles := t.Context(), newSeriesList(3*collectionWriteRows+1)
	// The last thing a transaction with new series does before it commits is to write this
	// table, and then it holds all its locks.
	if _, err := c.db.ExecContext(ctx, `CREATE TABLE locks_held(n BIGINT NOT NULL);
CREATE FUNCTION count_locks_held() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 INSERT INTO locks_held SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid();
 RETURN NULL;
END $$;
CREATE TRIGGER count_locks_held AFTER INSERT ON catalog_show_aired FOR EACH STATEMENT EXECUTE FUNCTION count_locks_held()`); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertCollectionTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	var parts, most, stored int
	if err := c.db.QueryRowContext(ctx, `SELECT count(*),max(n),(SELECT count(*) FROM catalog_titles WHERE type='show') FROM locks_held`).Scan(&parts, &most, &stored); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d series in %d parts, at most %d locks", stored, parts, most)
	if stored != len(titles) {
		t.Errorf("%d of %d series are stored", stored, len(titles))
	}
	if most < collectionWriteRows || most > 4*collectionWriteRows {
		t.Errorf("a part holds %d locks for %d series", most, collectionWriteRows)
	}
}

// What was written before a part failed stays, and the next refresh stores the rest.
func TestListGoesOnAfterAFailedPart(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	// A slow disk makes SQLite's parts smaller, and one can end right before the series.
	refuse, part := `CREATE TRIGGER no_more BEFORE INSERT ON catalog_titles WHEN NEW.title='Series 260' BEGIN SELECT RAISE(ABORT,'no more'); END`, 1
	allow := `DROP TRIGGER no_more`
	if store.DialectOf(c.db) == store.Postgres {
		refuse, part = `CREATE FUNCTION no_more() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no more'; END $$;
CREATE TRIGGER no_more BEFORE INSERT ON catalog_titles FOR EACH ROW WHEN (NEW.title='Series 260') EXECUTE FUNCTION no_more()`, collectionWriteRows
		allow += ` ON catalog_titles`
	}
	titles := newSeriesList(collectionWriteRows + 10)
	stored := func() (n int) {
		t.Helper()
		if err := c.db.QueryRowContext(t.Context(), `SELECT count(*) FROM catalog_titles WHERE type='show'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := c.db.ExecContext(t.Context(), refuse); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertCollectionTitles(t.Context(), titles); err == nil {
		t.Fatal("the failed part is not told")
	}
	if n := stored(); n == 0 || n > 260/part*part {
		t.Errorf("%d series are stored after a part failed", n)
	}
	if _, err := c.db.ExecContext(t.Context(), allow); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertCollectionTitles(t.Context(), titles); err != nil {
		t.Fatal(err)
	}
	if n := stored(); n != len(titles) {
		t.Errorf("%d of %d series are stored", n, len(titles))
	}
}
