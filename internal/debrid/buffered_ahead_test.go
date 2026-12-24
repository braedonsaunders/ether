package debrid

import (
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/segcache"
)

// countedDisk counts how often it is asked whether a block is on disk.
type countedDisk struct {
	*segcache.Cache
	checks atomic.Int64
}

func (c *countedDisk) Has(id string, seg int) bool {
	c.checks.Add(1)
	return c.Cache.Has(id, seg)
}

// A film that is wholly in the cache is counted from the cache's index. Asking
// the disk about each block held up reads, Stop and every viewer's pages.
func TestBufferedAheadOfACachedFilmAsksNoDisk(t *testing.T) {
	const blocks = 200
	r := newEngineRig(t, blocks*testBlock, -1)
	dir := t.TempDir()
	film, err := segcache.Open(dir, 1<<30, r.svc.log)
	if err != nil {
		t.Fatal(err)
	}
	first := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: film, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log})
	src, err := first.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, src)
	src.Close()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := film.Close(); err != nil {
		t.Fatal(err)
	}

	film, err = segcache.Open(dir, 1<<30, r.svc.log) // Ether starts again
	if err != nil {
		t.Fatal(err)
	}
	defer film.Close()
	if err := film.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	disk := &countedDisk{Cache: film}
	again := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: disk, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log})
	defer again.Close()
	src, err = again.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	source := src.(*httpSource)
	source.mu.Lock()
	source.last = 0 // the first block was read
	source.mu.Unlock()
	checks := disk.checks.Load()
	if got, want := source.BufferedAhead(), int64(blocks-1)*testBlock; got != want {
		t.Errorf("buffered ahead = %d, want %d", got, want)
	}
	if n := disk.checks.Load() - checks; n != 0 {
		t.Errorf("asked the disk about %d blocks, want 0", n)
	}
}
