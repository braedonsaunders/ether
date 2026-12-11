package resolver

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

// detailSlowIndexer answers a viewer's Play at once and holds a detail
// page's search until release.
type detailSlowIndexer struct {
	release  chan struct{}
	started  chan struct{}
	searches atomic.Int32
	results  []core.Release
}

func (i *detailSlowIndexer) Name() string { return "detail-slow" }
func (i *detailSlowIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	i.searches.Add(1)
	if core.IndexerPurpose(ctx) == core.IndexerPurposeDetail {
		close(i.started)
		select {
		case <-i.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return append([]core.Release(nil), i.results...), nil
}
func (i *detailSlowIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte("nzb:" + r.ID), nil
}

// A fresh Play never waits on a slow detail search for the same title: its
// own search starts at once and answers while the detail search still runs.
// (Sharing the sources' requests happens per source, in newznab.)
func TestFreshPlayDoesNotWaitOnDetailSearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idx := &detailSlowIndexer{release: make(chan struct{}), started: make(chan struct{}), results: variantReleases()}
		s := New(idx, nil, nil, testCfg(), Options{})
		defer s.Close()
		title := matrixTitle()
		done := s.RefillSearchCache(title)
		<-idx.started
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		got := make(chan int, 1)
		go func() {
			results, _, err := s.searchCached(ctx, searchRequestFor(title), true)
			if err != nil {
				t.Errorf("play search: %v", err)
			}
			got <- len(results)
		}()
		synctest.Wait()
		select {
		case n := <-got:
			if n != len(variantReleases()) {
				t.Fatalf("Play got %d releases", n)
			}
		default:
			t.Fatal("Play waited on the detail search")
		}
		close(idx.release)
		<-done
	})
}

// The early checks of a fresh Play take a running fresh detail search's
// rows as they arrive, and the feed ends when that search does or when
// Play's search stops it.
func TestFreshPlayEarlyChecksTakeDetailRows(t *testing.T) {
	for _, stopEarly := range []bool{false, true} {
		t.Run(map[bool]string{false: "detail search ends", true: "play stops the feed"}[stopEarly], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
				defer s.Close()
				title := matrixTitle()
				req := searchRequestFor(title)
				ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
				rr := core.ResolveRequest{Title: title, Client: appleTVCaps()}
				p := newSearchPreparation(ctx, s, rr, req, SelectProfile(testCfg().Quality, rr.Client, nil), "", false)
				defer p.close()
				ls := s.beginLiveSearch(req)
				refill := searchRefill{done: make(chan struct{}), live: ls}
				rows := variantReleases()
				ls.add(s, rows[:1])
				stop := p.feedFrom(s, refill, req)
				synctest.Wait()
				count := func() int {
					p.mu.Lock()
					defer p.mu.Unlock()
					return len(p.all)
				}
				if count() != 1 {
					t.Fatalf("early checks hold %d rows, want the detail search's 1", count())
				}
				if stopEarly {
					stop()
					ls.add(s, rows[1:2])
					synctest.Wait()
					if count() != 1 {
						t.Fatal("rows arrived after the feed stopped")
					}
					s.finishLiveSearch(ls, nil)
					return
				}
				ls.add(s, rows[1:2])
				synctest.Wait()
				if count() != 2 {
					t.Fatalf("early checks hold %d rows after a second batch, want 2", count())
				}
				s.finishLiveSearch(ls, nil)
				stop()
			})
		})
	}
}
