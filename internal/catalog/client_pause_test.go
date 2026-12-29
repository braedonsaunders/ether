package catalog

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The details of titles in collections are fetched when nobody waits for a page,
// never in the first two minutes after a start, and at the latest five minutes
// after their turn.
func TestCollectionDetailsStandBackForPeople(t *testing.T) {
	for _, tc := range []struct {
		name string
		busy func(since time.Duration) bool
		want time.Duration // when the first round begins to work
	}{
		{"nobody waits", func(time.Duration) bool { return false }, 2 * time.Minute},
		{"somebody waits for a while", func(since time.Duration) bool { return since < 3*time.Minute }, 3 * time.Minute},
		{"somebody always waits", func(time.Duration) bool { return true }, 7 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				c := &Catalog{}
				WithClientBusy(func() bool { return tc.busy(time.Since(start)) })(c)
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				var began atomic.Int64
				go c.collectionDetailsLoop(ctx, func(ctx context.Context, after core.RatingKey) (core.RatingKey, time.Duration) {
					if c.newClientPause().wait(ctx) {
						began.CompareAndSwap(0, int64(time.Since(start)))
					}
					return after, time.Hour
				})
				time.Sleep(tc.want - time.Second)
				synctest.Wait()
				if at := time.Duration(began.Load()); at != 0 {
					t.Fatalf("began after %s", at)
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if at := time.Duration(began.Load()); at < tc.want || at > tc.want+time.Second {
					t.Fatalf("began after %s, want %s", at, tc.want)
				}
			})
		})
	}
}

// One round waits five minutes in all, not five for each title.
func TestClientPauseHasOneLimitForARound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Catalog{clientBusy: func() bool { return true }}
		start := time.Now()
		pause := c.newClientPause()
		for range 25 {
			if !pause.wait(t.Context()) {
				t.Fatal("ended")
			}
		}
		if took := time.Since(start); took < clientPauseLimit || took > clientPauseLimit+time.Second {
			t.Fatalf("waited %s", took)
		}
	})
}

// Somebody who opens a page while a round runs isn't met by the rest of it.
func TestCollectionDetailsAskAgainBetweenTitles(t *testing.T) {
	c, calls := collectionSeriesCatalog(t)
	aired := time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC)
	addCollectionMembers(t, c, 7, true, bareShow(100, aired), bareShow(101, aired), bareShow(102, aired))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var asked atomic.Int64
	c.clientBusy = func() bool {
		if asked.Add(1) <= 2 { // before the round and before its first title
			return false
		}
		stop() // the page is open; the test needn't wait for the end of the pause
		return true
	}
	if _, err := c.warmCollectionDetails(ctx, 0); err == nil {
		t.Fatal("the round went on to its end")
	}
	if n := calls.Load(); n > 1 {
		t.Fatalf("%d series fetched while somebody waited, want at most the first", n)
	}
}

// A sync ends in minutes. The series of a new server's lists don't wait an hour
// for their details because one ran when their turn came.
func TestCollectionDetailsComeSoonAfterASync(t *testing.T) {
	c, calls := collectionSeriesCatalog(t)
	addCollectionMembers(t, c, 7, true, bareShow(100, time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC)))
	c.syncing.Store(true)
	after := core.ShowKey(99)
	next, wait := c.collectionDetailPass(t.Context(), after)
	if next != after || wait != collectionDetailBacklog || calls.Load() != 0 {
		t.Fatalf("during a sync: from %d, again after %s, %d fetched", next, wait, calls.Load())
	}
	c.syncing.Store(false)
	if _, _ = c.collectionDetailPass(t.Context(), next); calls.Load() != 1 {
		t.Fatalf("after the sync: %d series fetched, want 1", calls.Load())
	}
}
