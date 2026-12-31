package debrid

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The request of an ordinary read ends with it, although its caller goes on, and the one
// that a jump sends with the next jump.
func TestFolderReadsEndTheirRequests(t *testing.T) {
	for name, ahead := range map[string]int{"reading ahead": 0, "without that": -1} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, newMemCache())
				r.mib = 200 * time.Millisecond
				cfg := r.engine.svc.Config()
				cfg.ReadAheadChunks = ahead
				r.engine.svc.UpdateConfig(cfg)
				src := r.play()
				got := make([]byte, 1<<20)
				for _, mib := range []int64{100, 101, 300, 301, 500, 700, 900} {
					if _, err := src.ReadAtContext(t.Context(), got, mib<<20); err != nil || !bytes.Equal(got, farBytes(mib<<20, 1<<20)) {
						t.Fatalf("MiB %d: %v", mib, err)
					}
					time.Sleep(20 * time.Millisecond)
					r.mu.Lock()
					if ahead < 0 && r.open != 0 {
						t.Errorf("%d requests go on after the read of MiB %d", r.open, mib)
					}
					r.mu.Unlock()
				}
				if _, most := r.requests(); most > folderRequests || src.way.left.Load() {
					t.Errorf("%d requests at a time; left the address: %v", most, src.way.left.Load())
				}
			})
		})
	}
}

// unreadable names a block that it can't give.
type unreadable struct {
	*memCache
	block, tries int
}

// is goes by the block alone, as each film has a part of the cache.
func (c *unreadable) is(seg int) bool { return uint32(seg) == uint32(c.block) }

func (c *unreadable) Has(id string, seg int) bool { return c.is(seg) || c.memCache.Has(id, seg) }
func (c *unreadable) Get(id string, seg int) ([]byte, bool) {
	if c.is(seg) {
		c.tries++
		return nil, false
	}
	return c.memCache.Get(id, seg)
}
func (c *unreadable) Put(id string, seg int, data []byte) error {
	if c.is(seg) {
		return nil
	}
	return c.memCache.Put(id, seg, data)
}

// A block that the disk names but can't give is asked for.
func TestFolderReadsPastABrokenCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const at = 200 << 20
		cache := &unreadable{memCache: newMemCache(), block: at / defaultBlockSize}
		r := newFarService(t, cache)
		src := r.play()
		ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
		defer stop()
		got := make([]byte, 1000)
		_, err := src.ReadAtPrefetchContext(ctx, got, at)
		if asked, _ := r.requests(); err != nil || !bytes.Equal(got, farBytes(at, 1000)) || len(asked) != 1 || cache.tries > 3 {
			t.Errorf("%d tries on the disk, asked %v: %v", cache.tries, asked, err)
		}
	})
}

// Somebody who points at a picture gets it also when little is read ahead.
func TestFolderPictureBesideAShortReadAhead(t *testing.T) {
	const rate = 6 << 20
	for name, chunks := range map[string]int{"as Ether does": 0, "8 MiB": 1} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, newMemCache())
				cfg := r.engine.svc.Config()
				cfg.ReadAheadChunks = chunks
				r.engine.svc.UpdateConfig(cfg)
				src := r.play()
				src.SetPlaybackRate(rate)
				var after time.Duration
				began := time.Now()
				go func() {
					time.Sleep(3 * time.Second)
					if _, err := src.ReadAtPrefetchContext(core.WithPointedPreview(t.Context()), make([]byte, 1000), 900<<20); err == nil {
						after = time.Since(began) - 3*time.Second
					}
				}()
				for i := range int64(60) { // ten seconds
					r.plays(src, 100+i, 1)
					time.Sleep(time.Until(began.Add(time.Duration(i+1) * time.Second / 6)))
				}
				if after == 0 || after > 3*time.Second {
					t.Errorf("the picture came after %v", after)
				}
			})
		})
	}
}

// A play can end between the two steps of a thumbnail's request.
func TestFolderThumbnailWhileThePlayEnds(t *testing.T) {
	r := newFarService(t, newMemCache())
	p := r.play().web.folder
	free, ok := p.takeBeside(false)
	if !ok {
		t.Fatal("no place")
	}
	p.stop()
	done := make(chan bool)
	go func() {
		_, _, ok := p.enterBeside(t.Context(), free)
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok || p.beside {
			t.Errorf("a request may start %v, its place is taken %v", ok, p.beside)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("it hangs")
	}
}
