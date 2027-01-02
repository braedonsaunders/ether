package debrid

import (
	"bytes"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A film that lies on the disk as a whole starts and plays with its link long
// expired, its provider unreachable and its descriptor older than it is reused
// for.
func TestStoredFilmPlaysWithoutItsProvider(t *testing.T) {
	for name, later := range map[string]time.Duration{"expired link": 2 * time.Hour, "old descriptor": 30 * 24 * time.Hour} {
		for _, kind := range []string{"torbox", "realdebrid", "alldebrid", "premiumize"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				clock := &testClock{t: time.Unix(1_800_000_000, 0)}
				h := newHarnessWithClock(t, 2<<20, clock.now, kind)
				h.cacheEverywhere(testHash)
				rel := torrentRelease("rel-stored")
				raw, err := h.svc.Acquire(t.Context(), rel)
				if err != nil {
					t.Fatal(err)
				}
				cache := newMemCache()
				engine := func() *Engine {
					e := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: cache, HedgeDelay: -1, BlockSize: testBlock, Logger: h.svc.log})
					e.now = clock.now
					return e
				}
				play := core.WithExplicitPlay(t.Context())
				first := engine()
				src, err := first.Open(play, rel.ID, raw)
				if err != nil {
					t.Fatal(err)
				}
				readAll(t, src)
				src.Close()
				first.Close() // the last blocks are on disk once it has closed

				clock.add(later)
				p := h.provs[kind+"-0"]
				p.mu.Lock()
				p.authFail = true // whatever asks now is answered with an error
				p.mu.Unlock()
				h.media.Close()
				asked := p.totalCalls()

				e := engine()
				defer e.Close()
				for _, ctx := range []struct {
					name      string
					cacheOnly bool
				}{{name: "Play"}, {name: "Play beside an NZB", cacheOnly: true}} {
					play := core.WithExplicitPlay(t.Context())
					if ctx.cacheOnly {
						play = WithPlayCacheOnly(play)
					}
					got, err := h.svc.Acquire(play, rel)
					if err != nil {
						t.Fatalf("%s: descriptor: %v", ctx.name, err)
					}
					if ok, err := e.CheckRelease(play, rel.ID, got); !ok || err != nil {
						t.Fatalf("%s: check: %v, %v", ctx.name, ok, err)
					}
					src, err := e.Open(play, rel.ID, got)
					if err != nil {
						t.Fatalf("%s: open: %v", ctx.name, err)
					}
					if !bytes.Equal(readAll(t, src), h.media.data) {
						t.Fatalf("%s: read other bytes than the film's", ctx.name)
					}
					src.Close()
				}
				if n := p.totalCalls() - asked; n != 0 {
					t.Fatalf("the provider was asked %d times", n)
				}
				// A check nobody pressed Play for asks about the provider's copy.
				if ok, err := e.CheckRelease(t.Context(), rel.ID, raw); ok && err == nil {
					t.Fatal("a check of the provider's copy passed without the provider")
				}
			})
		}
	}
}
