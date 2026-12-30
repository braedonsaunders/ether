package debrid

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// awaitDisk waits until no block of the file is on its way to the disk.
func awaitDisk(t *testing.T, f *remoteFile) {
	t.Helper()
	if !waitUntil(time.Minute, func() bool {
		f.bmu.Lock()
		defer f.bmu.Unlock()
		return len(f.writing) == 0
	}) {
		t.Fatal("the blocks were not stored")
	}
}

// A held read gives what is in memory or on disk and never asks the debrid
// service, whatever is missing.
func TestHeldReadNeverAsksTheService(t *testing.T) {
	const blocks = 40
	r := newEngineRig(t, blocks*testBlock, -1)
	disk, err := segcache.Open(t.TempDir(), 1<<30, r.svc.log)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	var hold atomic.Pointer[chan struct{}]
	var asked atomic.Int64
	eng := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: disk, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log,
		WrapMediaTransport: func(next http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				asked.Add(1)
				if gate := hold.Load(); gate != nil {
					select {
					case <-*gate:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				return next.RoundTrip(req)
			})
		}})
	defer eng.Close()
	opened, err := eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	src := opened.(*httpSource)
	fetch := func(from, to int64) {
		t.Helper()
		buf := make([]byte, (to-from)*testBlock)
		if n, err := src.ReadAtPrefetchContext(t.Context(), buf, from*testBlock); n != len(buf) || err != nil {
			t.Fatalf("fetch %d to %d: %d, %v", from, to, n, err)
		}
		awaitDisk(t, src.f)
	}
	held := func(what string, off, length, want int64) {
		t.Helper()
		before, used := asked.Load(), disk.Metrics()
		if got := src.HeldFrom(off, length); got != want {
			t.Errorf("%s: %d bytes held from %d, want %d", what, got, off, want)
		}
		buf := make([]byte, length)
		n, err := src.ReadHeldAtContext(t.Context(), buf, off)
		if int64(n) != want || !bytes.Equal(buf[:n], r.media.data[off:off+want]) {
			t.Errorf("%s: read %d bytes at %d, want %d", what, n, off, want)
		}
		if short := want < length; short != (err != nil) || short && !errors.Is(err, core.ErrNotAvailable) && err != io.EOF {
			t.Errorf("%s: error %v", what, err)
		}
		if n := asked.Load() - before; n != 0 {
			t.Errorf("%s: %d requests to the service", what, n)
		}
		if now := disk.Metrics(); now != used {
			t.Errorf("%s: counts as use of the disk cache: %+v, was %+v", what, now, used)
		}
	}

	parts := src.HeldParts()
	fetch(10, 14)
	if now := src.HeldParts(); now == parts {
		t.Error("four new blocks do not show")
	}
	held("whole blocks", 10*testBlock, 4*testBlock, 4*testBlock)
	held("inside blocks", 11*testBlock+7, testBlock, testBlock)
	held("part of it", 12*testBlock+7, 4*testBlock, 2*testBlock-7)
	held("nothing", 20*testBlock, testBlock, 0)

	src.f.dropMemory()
	eng.memoryCache.Clear()
	held("on disk only", 10*testBlock, 4*testBlock, 4*testBlock)
	fetch(39, 40)
	held("end of the file", 39*testBlock, 2*testBlock, testBlock)

	// Blocks on their way do not count, and nobody waits for them.
	gate := make(chan struct{})
	hold.Store(&gate)
	before := asked.Load()
	done := make(chan error, 1)
	go func() {
		_, err := src.ReadAtPrefetchContext(context.Background(), make([]byte, 2*testBlock), 24*testBlock)
		done <- err
	}()
	if !waitUntil(10*time.Second, func() bool { return asked.Load() > before }) {
		t.Fatal("the read did not start")
	}
	held("on its way", 24*testBlock, 2*testBlock, 0)
	held("up to what is on its way", 13*testBlock, 12*testBlock, testBlock)
	hold.Store(nil)
	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	awaitDisk(t, src.f)

	// Thrown out between the look and the read.
	src.f.dropMemory()
	eng.memoryCache.Clear()
	if got := src.HeldFrom(10*testBlock, 4*testBlock); got != 4*testBlock {
		t.Fatalf("%d bytes held before they are thrown out", got)
	}
	if err := disk.Remove(r.rel.ID); err != nil {
		t.Fatal(err)
	}
	held("thrown out", 10*testBlock, 4*testBlock, 0)
	// The index still names the file that somebody deleted.
	fetch(10, 11)
	src.f.dropMemory()
	eng.memoryCache.Clear()
	asks := asked.Load()
	if src.HeldFrom(10*testBlock, testBlock) != testBlock {
		t.Fatal("block is not in the index")
	}
	if err := filepath.WalkDir(disk.Directory(), func(path string, _ fs.DirEntry, err error) error {
		if err == nil && filepath.Ext(path) == ".seg" {
			err = os.Remove(path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := src.ReadHeldAtContext(t.Context(), make([]byte, testBlock), 10*testBlock); n != 0 || !errors.Is(err, core.ErrNotAvailable) {
		t.Errorf("deleted block: %d, %v", n, err)
	}
	if asked.Load() != asks {
		t.Error("a deleted block was asked for")
	}
}

// indexedCache is a memCache that names what it has, as the disk cache does.
type indexedCache struct{ heldCache }

func (c indexedCache) HasIndexedSegment(id string, seg int) bool { return c.Has(id, seg) }
func (c indexedCache) ReadIndexedSegment(id string, seg int) ([]byte, bool) {
	return c.Get(id, seg)
}
func (c indexedCache) IndexedSegments(string) int { return int(c.puts.Load()) }

// A block that waits for the disk is here, and stays here when it gets there. A
// kept file's blocks have a place of their own in the cache.
func TestHeldReadOfBlocksOnTheirWayToTheDisk(t *testing.T) {
	const blocks = 40
	for _, kept := range []bool{false, true} {
		t.Run(map[bool]string{false: "a film", true: "a kept film"}[kept], func(t *testing.T) {
			r := newEngineRig(t, blocks*testBlock, -1)
			cache := indexedCache{heldCache{r.cache, make(chan struct{})}}
			r.eng.cache = cache
			opened, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
			if err != nil {
				t.Fatal(err)
			}
			defer opened.Close()
			src := opened.(*httpSource)
			if kept {
				src.f.part = 7
			}
			parts := src.HeldParts()
			want := make([]byte, 4*testBlock)
			if n, err := src.ReadAtPrefetchContext(t.Context(), want, 10*testBlock); n != len(want) || err != nil {
				t.Fatalf("fetch: %d, %v", n, err)
			}
			held := func(what string) {
				t.Helper()
				src.f.dropMemory()
				r.eng.memoryCache.Clear()
				if src.HeldParts() == parts {
					t.Errorf("%s: four new blocks do not show", what)
				}
				if got := src.HeldFrom(10*testBlock, 5*testBlock); got != int64(len(want)) {
					t.Errorf("%s: %d bytes held, want %d", what, got, len(want))
				}
				got := make([]byte, len(want))
				if n, err := src.ReadHeldAtContext(t.Context(), got, 10*testBlock); n != len(got) || err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s: %d bytes read, %v", what, n, err)
				}
			}
			asks, own, last := r.eng.Stats().BlocksFetched, slices.Clone(src.own.bits), src.last
			held("on their way")
			close(cache.let)
			awaitDisk(t, src.f)
			held("on the disk")
			if n := r.eng.Stats().BlocksFetched; n != asks {
				t.Errorf("%d blocks were asked for", n-asks)
			}
			if !slices.Equal(src.own.bits, own) || src.last != last {
				t.Error("a held read counts as one of the player")
			}
		})
	}
}
