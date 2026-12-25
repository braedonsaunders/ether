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
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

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
