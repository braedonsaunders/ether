package playback

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

// Cache cleanup on one server holds the shared pool's lock for seconds. A
// film start on another answers meanwhile and still counts its play once.
func TestStartDuringSharedPoolCleanup(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("requires PostgreSQL advisory locks")
	}
	cache, err := segcache.OpenShared(t.TempDir(), 1<<20, db, "node", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cache.Close() })
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"}, func(h *harness, _ *Options) { h.testCache = cache })

	cleanup, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup.Rollback()
	if err := store.LockKey(ctx, store.Postgres, cleanup, "segcache:pool"); err != nil {
		t.Fatal(err)
	}
	h.prepare(owner, movieKey, "viewer")
	if err := cleanup.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Close writes what is still queued.
	h.m.Close()
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	var plays int
	var provenance string
	if err := db.QueryRowContext(ctx, `SELECT plays,provenance FROM segcache_releases WHERE release_id=?`, "A").Scan(&plays, &provenance); err != nil {
		t.Fatal(err)
	}
	if plays != 1 || !strings.Contains(provenance, core.CacheCausePlaying) {
		t.Fatalf("plays=%d provenance=%s", plays, provenance)
	}
}
