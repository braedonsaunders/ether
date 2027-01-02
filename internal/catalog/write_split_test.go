package catalog

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A chunk that a save interrupts goes on with half of its titles, down to one, and
// each title is written once.
func TestChunkThatGaveWayGoesOnWithHalf(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir()) // only a file has a queue of writers
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	saved := make(chan error, 64)
	saves := 0
	var tried, written []int
	err = c.writePaced(ctx, 20, 16, nil, nil, func(ctx context.Context, start, end int) error {
		tried = append(tried, end-start)
		err := c.runWriteChunk(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES('chunk','') ON CONFLICT(k) DO UPDATE SET v=v||'x'`); err != nil {
				return err
			}
			if end-start > 2 {
				saves++
				go func() {
					_, err := c.db.ExecContext(t.Context(), `INSERT INTO catalog_meta(k,v) VALUES('save','') ON CONFLICT(k) DO UPDATE SET v=v||'x'`)
					saved <- err
				}()
				<-ctx.Done() // a slow disk
				return ctx.Err()
			}
			return nil
		})
		if err == nil {
			for i := start; i < end; i++ {
				written = append(written, i)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for range saves {
		if err := <-saved; err != nil {
			t.Fatal(err)
		}
	}
	if tried[0] != 16 || saves == 0 || slices.Contains(tried[1:], 16) {
		t.Fatalf("chunks of %v titles, %d saves", tried, saves)
	}
	for i := range 20 {
		if len(written) != 20 || written[i] != i {
			t.Fatalf("titles written: %v", written)
		}
	}
}

// A long list is not one transaction: it would hold SQLite's only writer to its end.
func TestCollectionListIsStoredInParts(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	titles := make([]core.Title, 3*summaryWriteRows)
	for i := range titles {
		titles[i] = core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: "Film", Year: 2001}
	}
	before := c.writeGen.Load()
	if err := c.UpsertCollectionTitlesAt(t.Context(), titles, time.Unix(1_700_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM catalog_titles`).Scan(&stored); err != nil || stored != len(titles) {
		t.Fatalf("%d of %d titles, %v", stored, len(titles), err)
	}
	if parts := c.writeGen.Load() - before; store.DialectOf(c.db) == store.SQLite && parts < 3 {
		t.Fatalf("stored in %d transactions", parts)
	}
}
