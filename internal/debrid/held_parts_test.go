package debrid

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// keptPayload is the payload of a kept copy of the same file.
func keptPayload(t *testing.T, raw []byte) []byte {
	t.Helper()
	p, err := DecodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	p.Held, p.HeldAccount, p.HeldChoice = true, "account", &HeldChoice{}
	return p.Encode()
}

// A film lies on the disk as a whole, from an ordinary play or from a play of the kept
// copy, and TorBox refuses for five minutes. The other of the two has to be read from
// TorBox: its Play is told so at once and does not start to end at the first block.
func TestPausedTorBoxKnowsWhoseFilmIsStored(t *testing.T) {
	clock := newClock()
	h := newHarnessWithClock(t, 40*testBlock, clock.now, "torbox")
	h.cacheEverywhere(testHash)
	raw, err := h.svc.Acquire(t.Context(), torrentRelease("film"))
	if err != nil {
		t.Fatal(err)
	}
	ordinary, kept := raw, keptPayload(t, raw)
	for _, tc := range []struct {
		name          string
		stored, other []byte
	}{{"stored before it was kept", ordinary, kept}, {"stored as the kept copy", kept, ordinary}} {
		t.Run(tc.name, func(t *testing.T) {
			cache, err := segcache.Open(t.TempDir(), 1<<30, h.svc.log)
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			eng := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: cache, Now: clock.now, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
			defer eng.Close()
			ctx := core.WithExplicitPlay(t.Context())
			src, err := eng.Open(ctx, "film", tc.stored)
			if err != nil {
				t.Fatal(err)
			}
			readAll(t, src)
			src.Close()
			p, _ := DecodePayload(raw)
			eng.torBoxMedia.mu.Lock()
			for _, host := range eng.torBoxMedia.hosts {
				host.pausedUntil, host.retryAt = clock.now().Add(5*time.Minute), time.Time{}
			}
			eng.torBoxMedia.mu.Unlock()
			if !eng.torBoxHostPaused(p.Provider, p.URL) {
				t.Fatal("TorBox is not paused")
			}
			if src, err := eng.Open(ctx, "film", tc.stored); err != nil {
				t.Errorf("the film that is stored: %v", err)
			} else {
				src.Close()
			}
			src, err = eng.Open(ctx, "film", tc.other)
			if wait := core.SourceRetryAt(err).Sub(clock.now()); wait != 5*time.Minute {
				t.Errorf("the other: %v, %v", src, err)
			}
		})
	}
}

// A preload of a kept copy names the blocks where they are.
func TestDurablePrefetchOfAKeptCopy(t *testing.T) {
	r := newEngineRig(t, 5*testBlock+7, -1)
	cache := newMemCache()
	eng := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: cache, HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log, Now: r.svc.now})
	defer eng.Close()
	var slots []core.DurableSlot
	ctx := core.ObserveDurableSlots(t.Context(), func(s core.DurableSlot) { slots = append(slots, s) })
	if err := eng.DurablePrefetch(ctx, r.rel.ID, keptPayload(t, r.pl), 0, 5*testBlock+7); err != nil {
		t.Fatal(err)
	}
	if len(slots) != 6 {
		t.Fatalf("%d blocks", len(slots))
	}
	for _, s := range slots {
		data, ok := cache.Get(r.rel.ID, s.Index)
		if !ok || int64(len(data)) != s.Size || string(data[:8]) != string(s.Tag) || core.SegmentPart(s.Index) == 0 {
			t.Errorf("block %d: %d bytes, there %t", s.Index, len(data), ok)
		}
	}
}

// A direct play jumps ahead of its reserve, to blocks that another play of the release
// has stored as another file. They are asked for on several connections, as if nothing
// lay there.
func TestRefillBesideAnotherFilesBlocks(t *testing.T) {
	const block, from, length = 512 << 10, 64 << 20, 32 << 20
	svc, raw := laneRig(t, "realdebrid")
	ordinary, kept := raw, keptPayload(t, raw)
	for _, tc := range []struct {
		name          string
		plays, stored []byte
	}{{"a kept copy", kept, ordinary}, {"an ordinary play", ordinary, kept}} {
		synctest.Test(t, func(t *testing.T) {
			took := map[bool]time.Duration{}
			for _, beside := range []bool{false, true} {
				cdn := &laneCDN{rate: 40e6 / 8, pieces: map[int64]bool{}}
				engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
				if beside {
					p, _ := DecodePayload(tc.stored)
					f := engine.newFile("lanes", p)
					for idx := int64(from / block); idx < (from+2*length)/block; idx++ {
						data := make([]byte, block)
						for i := range data {
							data[i] = laneByte(idx*block + int64(i))
						}
						f.diskPut(t.Context(), idx, data)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				opened, err := engine.Open(ctx, "lanes", tc.plays)
				if err != nil {
					t.Fatal(err)
				}
				src := opened.(*httpSource)
				src.SetPlaybackRate(24e6 / 8)
				window := new(core.WarmReadWindow)
				window.Observe(from)
				go func() { _, _, _ = src.PrefetchPlaybackRange(ctx, window, from, 256<<20) }()
				time.Sleep(time.Second)
				rctx, done := src.WithDirectRange(ctx, from+4<<20, length)
				began, buf := time.Now(), make([]byte, block)
				for pos := int64(from + 4<<20); pos < from+4<<20+length; pos += block {
					if n, err := src.ReadAtContext(rctx, buf, pos); n != block || err != nil || buf[0] != laneByte(pos) {
						t.Fatalf("read %d at %d: %v", n, pos, err)
					}
				}
				took[beside] = time.Since(began)
				done()
				opened.Close()
				cancel()
				engine.Close()
				time.Sleep(time.Minute)
			}
			if d := took[true] - took[false]; d > time.Second {
				t.Errorf("%s: %v beside the other file, %v without", tc.name, took[true], took[false])
			}
			t.Log(fmt.Sprint(tc.name, " ", took))
		})
	}
}
