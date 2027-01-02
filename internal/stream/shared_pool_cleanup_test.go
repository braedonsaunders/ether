package stream

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

// The quality check before a film start gives its verdict while cache cleanup
// holds the shared pool's lock, and its record is written afterwards.
func TestCheckDuringSharedPoolCleanup(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("requires PostgreSQL advisory locks")
	}
	cache, err := segcache.OpenShared(t.TempDir(), 1<<20, db, "node", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cache.Close() })
	f := newFakeFetcher()
	e := newTestEngine(t, f, cache, Options{})
	nzb := post(t, f, 1024, postFile{name: "film.mkv", data: mkvBytes(7, 4096)})

	cleanup, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup.Rollback()
	if err := store.LockKey(ctx, store.Postgres, cleanup, "segcache:pool"); err != nil {
		t.Fatal(err)
	}
	if healthy, err := e.CheckRelease(ctx, "film", nzb); !healthy || err != nil {
		t.Fatalf("check: %v, %v", healthy, err)
	}
	if err := cleanup.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Close writes what is still queued.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	var provenance string
	if err := db.QueryRowContext(ctx, `SELECT provenance FROM segcache_releases WHERE release_id=?`, "film").Scan(&provenance); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(provenance, core.CacheCauseQualityCheck) {
		t.Fatalf("provenance=%s", provenance)
	}
}
