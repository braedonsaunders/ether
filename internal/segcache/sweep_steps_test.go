package segcache

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

// countingPool notes for each time the allocation lock was held how many segment
// files were deleted meanwhile.
type countingPool struct {
	mu      sync.Mutex
	files   func() int
	held    int
	deleted int
}

func (p *countingPool) WithAllocation(_ context.Context, fn func(int64, int64, FileCandidates) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.files()
	err := fn(0, 0, nil)
	p.held++
	p.deleted += before - p.files()
	return err
}

func (*countingPool) FileUsage() (int64, int64, error) { return 0, 0, nil }

func segFiles(t *testing.T, c *Cache) int {
	files, err := filepath.Glob(filepath.Join(c.dataDir, "*", "*", "*"+segExt))
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

// A sweep gives the lock that every write needs away between its steps and
// deletes nothing while it holds it.
func TestASweepGivesTheWritersTheirLock(t *testing.T) {
	c := openT(t, t.TempDir(), 0)
	const segments, size = 90, 1 << 20
	for i := range segments {
		mustPut(t, c, "old", i, make([]byte, size))
	}
	c.indexed.Store(true)
	pool := &countingPool{files: func() int { return segFiles(t, c) }}
	c.SetFilePool(pool)
	held := pool.held
	c.SetBudget(10 * size) // 80 MiB have to go
	if n := pool.held - held; n < 3 {
		t.Errorf("80 MiB went in %d steps, want one for each 32 MiB", n)
	}
	if pool.deleted != 0 {
		t.Errorf("%d files were deleted while the lock was held", pool.deleted)
	}
	if used, _ := c.SegmentUsage(); used > 10*size {
		t.Errorf("%d bytes are left over the limit", used-10*size)
	}
	if n := segFiles(t, c); n > 10 {
		t.Errorf("%d files are left on disk", n)
	}
}
