package segcache

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestReleaseCacheState(t *testing.T) {
	const sz = 100
	for _, backend := range []string{"local", "shared"} {
		t.Run(backend, func(t *testing.T) {
			var c *Cache
			if backend == "shared" {
				db, err := store.OpenMemory(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				c, err = OpenShared(t.TempDir(), 0, db, "a", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
			} else {
				c = openT(t, t.TempDir(), 0)
			}
			for seg := range 4 {
				mustPut(t, c, "played", seg, payload("played", seg, 0, sz))
				mustPut(t, c, "nosize", seg, payload("nosize", seg, 0, sz))
			}
			have := c.ReleaseBytes("played")
			c.RecordProvenance(core.CacheProvenance{ReleaseID: "played", File: "f.mkv", Size: have * 3, Cause: core.CacheCausePlaying, Play: true})
			b, size, lp := c.ReleaseCacheState("played")
			if b != have || size != have*3 || lp.IsZero() || time.Since(lp) > time.Minute {
				t.Errorf("played state = %d %d %v", b, size, lp)
			}
			b, size, lp = c.ReleaseCacheState("nosize")
			if b != have || size != 0 || !lp.IsZero() {
				t.Errorf("size-unknown state = %d %d %v", b, size, lp)
			}
			if b, size, lp = c.ReleaseCacheState("missing"); b != 0 || size != 0 || !lp.IsZero() {
				t.Errorf("missing state = %d %d %v", b, size, lp)
			}
		})
	}
}

// After a restart the startup index runs in the background; until it is done a
// release nobody touched yet must still report its bytes, size and last play
// from disk (a complete copy must not read 0 bytes for minutes).
func TestReleaseCacheStateBeforeStartupIndex(t *testing.T) {
	dir := t.TempDir()
	c := openT(t, dir, 0)
	for seg := range 3 {
		mustPut(t, c, "cold", seg, payload("cold", seg, 0, 100))
	}
	have := c.ReleaseBytes("cold")
	c.RecordProvenance(core.CacheProvenance{ReleaseID: "cold", File: "f.mkv", Size: have, Cause: core.CacheCausePlaying, Play: true})
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	again := openT(t, dir, 0)
	if again.indexed.Load() {
		t.Fatal("test needs a cache whose startup index has not run")
	}
	b, size, lp := again.ReleaseCacheState("cold")
	if b != have || size != have || lp.IsZero() {
		t.Fatalf("before index: state = %d %d %v, want %d %d and a last play", b, size, lp, have, have)
	}
	if b, _, _ := again.ReleaseCacheState("missing"); b != 0 {
		t.Fatalf("missing release reads %d bytes", b)
	}
	if err := again.indexDisk(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b2, size2, _ := again.ReleaseCacheState("cold"); b2 != b || size2 != size {
		t.Fatalf("index and disk peek disagree: %d %d vs %d %d", b2, size2, b, size)
	}
}
