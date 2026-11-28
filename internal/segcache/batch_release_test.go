package segcache

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Unused shared batch headroom goes back to the pool once the batch window
// ends by the cache's clock, even when no further segment write arrives.
func TestSharedSegmentBatchReleasedAfterWindow(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := OpenShared(t.TempDir(), 1000, db, "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	var clock atomic.Int64
	clock.Store(time.Unix(1_800_000_000, 0).UnixNano())
	c.now = func() time.Time { return time.Unix(0, clock.Load()) }
	c.SetFilePool(&emptyPool{})
	vol := &fakeVolume{total: 10000}
	vol.cache = func() int64 { used, _ := c.Usage(); return used }
	c.SetDiskUsage(vol.usage)

	reserved := func() int64 {
		var n sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT SUM(bytes) FROM segcache_writes`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n.Int64
	}
	lease := func() string {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.batchID
	}
	mustPut(t, c, "burst", 0, make([]byte, 20))
	first := lease()
	if first == "" || reserved() == 0 {
		t.Fatal("expected a batched reservation after the first segment")
	}

	// Inside the window the batch stays, for the heartbeat and for its timer.
	clock.Add(int64(headroomRefreshEvery) - 1)
	c.shared.heartbeat()
	c.releaseBatchIf(first, true)
	if reserved() == 0 {
		t.Fatal("batch released before its window ended")
	}

	// A timer that fires late for an older lease must not end a newer batch.
	clock.Add(2)
	c.releaseBatchIf("older-lease", true)
	if reserved() == 0 {
		t.Fatal("a stale lease released the current batch")
	}

	c.shared.heartbeat()
	if got := reserved(); got != 0 {
		t.Fatalf("batch headroom still reserved after the window: %d bytes", got)
	}
	c.mu.Lock()
	left := c.batchBytes
	c.mu.Unlock()
	if left != 0 {
		t.Fatalf("local batch headroom = %d after release", left)
	}
}

// The expiry timer takes the same path with the lease it was started for.
func TestSegmentBatchTimerReleaseUsesCacheClock(t *testing.T) {
	c, _, clock := batchVolume(t)
	mustPut(t, c, "a", 0, make([]byte, 20))
	c.mu.Lock()
	had := c.batchBytes
	c.mu.Unlock()
	if had == 0 {
		t.Fatal("expected unspent batch headroom")
	}
	c.releaseBatchIf("", true) // the timer fired early by the fake clock's reckoning
	c.mu.Lock()
	kept := c.batchBytes
	c.mu.Unlock()
	if kept != had {
		t.Fatalf("batch headroom %d -> %d before the window ended", had, kept)
	}
	clock.Add(int64(headroomRefreshEvery))
	c.releaseBatchIf("", true)
	c.mu.Lock()
	left := c.batchBytes
	c.mu.Unlock()
	if left != 0 {
		t.Fatalf("batch headroom = %d after the window ended", left)
	}
}
