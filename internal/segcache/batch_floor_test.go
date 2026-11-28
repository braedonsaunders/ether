package segcache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// emptyPool is a media pool with no plugin files; like the real one it runs
// admissions one at a time.
type emptyPool struct{ mu sync.Mutex }

func (p *emptyPool) WithAllocation(fn func(accounted, unwritten int64, files FileCandidates) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fn(0, 0, nil)
}
func (*emptyPool) FileUsage() (int64, int64, error) { return 0, 0, nil }

// batchVolume is a 10000-byte volume (500-byte floor) shared with another
// writer, and a local cache with a fake clock that never advances by itself.
func batchVolume(t *testing.T) (*Cache, *fakeVolume, *atomic.Int64) {
	t.Helper()
	var clock atomic.Int64
	clock.Store(time.Unix(1_800_000_000, 0).UnixNano())
	c, err := openLocal(t.TempDir(), 0, nil, func() time.Time { return time.Unix(0, clock.Load()) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	vol := &fakeVolume{total: 10000}
	vol.cache = func() int64 { used, _ := c.Usage(); return used }
	c.indexed.Store(true)
	c.SetFilePool(&emptyPool{})
	c.SetDiskUsage(vol.usage)
	return c, vol, &clock
}

// Segments granted from a batch must not spend space another writer took
// since the free-space reading the batch was sized from.
func TestBatchedSegmentAdmissionRechecksFreeSpace(t *testing.T) {
	c, vol, _ := batchVolume(t)
	mustPut(t, c, "a", 0, make([]byte, 20)) // measures the volume, opens a batch
	// Another program fills the disk inside the batch window: 10 bytes free
	// below the 500-byte floor.
	vol.other.Store(9490)
	err := c.Put("a", 1, make([]byte, 20))
	if !errors.Is(err, ErrPoolFull) {
		t.Fatalf("Put below the free-space floor = %v, want ErrPoolFull", err)
	}
	if _, free, _ := vol.usage(); free < 500-20 {
		t.Fatalf("free space %d fell below the floor", free)
	}
}

// A non-batched admission inside the refresh window measures the volume
// again instead of estimating from the last reading.
func TestSegmentAdmissionMeasuresVolumeAgain(t *testing.T) {
	c, vol, _ := batchVolume(t)
	mustPut(t, c, "a", 0, make([]byte, 20))
	vol.other.Store(9490)
	// Larger than the batch headroom, so it needs a full admission.
	err := c.Put("b", 0, make([]byte, 4900))
	if !errors.Is(err, ErrPoolFull) {
		t.Fatalf("Put below the free-space floor = %v, want ErrPoolFull", err)
	}
}

// Concurrent writers never take more than the volume has above the floor.
func TestBatchedSegmentAdmissionHoldsFloorUnderConcurrentWriters(t *testing.T) {
	for round := 0; round < 10; round++ {
		c, vol, _ := batchVolume(t)
		vol.other.Store(9300) // room for 200 bytes above the floor
		var wg sync.WaitGroup
		start := make(chan struct{})
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				<-start
				for i := 0; i < 5; i++ {
					_ = c.Put("w", w*10+i, make([]byte, 20))
				}
			}(w)
		}
		close(start)
		wg.Wait()
		if _, free, _ := vol.usage(); free < 500 {
			t.Fatalf("round %d: free space %d fell below the 500-byte floor", round, free)
		}
	}
}

// The same re-check holds on a shared cache, where the unspent batch is a
// segcache_writes row other nodes count as pending.
func TestSharedBatchedSegmentAdmissionRechecksFreeSpace(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c, err := OpenShared(t.TempDir(), 0, db, "node-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	now := time.Unix(1_800_000_000, 0)
	c.now = func() time.Time { return now }
	vol := &fakeVolume{total: 10000}
	vol.cache = func() int64 { used, _ := c.Usage(); return used }
	c.SetFilePool(&emptyPool{})
	c.SetDiskUsage(vol.usage)
	mustPut(t, c, "a", 0, make([]byte, 20))
	vol.other.Store(9490)
	if err := c.Put("a", 1, make([]byte, 20)); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("Put below the free-space floor = %v, want ErrPoolFull", err)
	}
}
