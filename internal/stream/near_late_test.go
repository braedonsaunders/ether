package stream

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// pacedFetcher sends the n-th article asked for at the n-th pace, in bytes
// every 100 ms, and keeps what the first was told about coming too late.
type pacedFetcher struct {
	*fakeFetcher
	paces []int

	mu    sync.Mutex
	asked int
	late  func() bool
}

func (f *pacedFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	f.mu.Lock()
	pace := f.paces[f.asked]
	if f.asked++; f.asked == 1 {
		f.late = core.UsenetLate(ctx)
	}
	f.mu.Unlock()
	receive := core.SourceProgressFrom(ctx).Received
	for sent := 0; sent < 50<<10; sent += pace {
		if err := quietFor(ctx, 100*time.Millisecond); err != nil {
			return nil, core.ArticlePart{}, err
		}
		if pace > 0 {
			receive(pace)
		}
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

// An article of the near read-ahead is worth a second order when the player
// would read it before it arrives, and another one arrives much faster or has
// done so meanwhile. If all are slow, it is the line.
func TestAnArticleIsLateWhenOthersArriveFaster(t *testing.T) {
	const slow, quick = 200, 1000 // of 50 KiB: in 25 and in 5 seconds
	for _, tc := range []struct {
		name  string
		paces []int
		read  time.Duration // the player gets there
		late  bool
	}{
		{"it creeps, another doesn't", []int{slow, quick}, 10 * time.Second, true},
		{"it creeps, another has just arrived", []int{slow, 50 << 10}, 10 * time.Second, true},
		{"no byte yet, another has just arrived", []int{0, 50 << 10}, 6 * time.Second, true},
		{"no byte yet, another creeps", []int{0, slow}, 6 * time.Second, false},
		{"both creep", []int{slow, slow}, 10 * time.Second, false},
		{"it creeps alone", []int{slow}, 10 * time.Second, false},
		{"it creeps, but arrives in time", []int{slow, quick}, time.Minute, false},
		{"no byte yet, another comes too late itself", []int{0, quick}, 6 * time.Second, false},
		{"no byte yet, but there is time", []int{0, quick}, time.Minute, false},
		{"no byte of any", []int{0, 0}, 6 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &pacedFetcher{fakeFetcher: newFakeFetcher(), paces: tc.paces}
				e := newTestEngine(t, f, &memSegmentCache{}, Options{Retries: -1})
				rel, err := e.acquire(post(t, f.fakeFetcher, 50<<10, postFile{name: "film.mkv", data: mkvBytes(9, 200<<10)}))
				if err != nil {
					t.Fatal(err)
				}
				defer e.release(rel)
				pf := rel.files[0]
				pf.learn(0, 0, 50<<10, 200<<10, 4)
				read := time.Now().Add(tc.read)
				ctx, cancel := context.WithCancel(t.Context())
				var wg sync.WaitGroup
				for i := range tc.paces {
					wg.Go(func() {
						_, _ = e.segment(ctx, rel, pf, i, core.PriorityReadahead, fetchOpts{
							cacheID: "film", near: func() time.Duration { return time.Until(read) },
						})
					})
					synctest.Wait()
				}
				time.Sleep(4050 * time.Millisecond)
				f.mu.Lock()
				late := f.late
				f.mu.Unlock()
				if got := late(); got != tc.late {
					t.Errorf("late: %v, want %v", got, tc.late)
				}
				cancel()
				wg.Wait()
			})
		})
	}
}
