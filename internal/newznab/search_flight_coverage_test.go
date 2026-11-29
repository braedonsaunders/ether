package newznab

import (
	"context"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// waitingCtx reports, through waiting, the first time a search flight
// selects on it, that is when it waits for the leader.
type waitingCtx struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitingCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// A search that joins another's indexer request gets the leader's
// releases but not its coverage (one subquery of the leader may have
// failed), so it counts as incomplete and its gather as missing part of
// the search; the leader keeps its own. A waiter whose leader was
// cancelled runs the request itself and keeps its own coverage and
// gather.
func TestSearchFlightFollowerCountsIncomplete(t *testing.T) {
	for _, leaderErr := range []error{nil, context.Canceled} {
		var g searchFlights
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		leaderCtx, leader := core.WithSearchCoverage(t.Context())
		leaderCtx, leaderGather, _ := core.WithSearchGather(leaderCtx)
		go func() {
			defer close(done)
			_, _ = g.run(leaderCtx, "k", nil, func() ([]core.Release, error) {
				close(started)
				<-release
				return []core.Release{{ID: "leader"}}, leaderErr
			})
		}()
		<-started
		wc := &waitingCtx{Context: t.Context(), waiting: make(chan struct{})}
		followerCtx, follower := core.WithSearchCoverage(wc)
		followerCtx, followerGather, _ := core.WithSearchGather(followerCtx)
		got := make(chan []core.Release, 1)
		go func() {
			out, _ := g.run(followerCtx, "k", nil, func() ([]core.Release, error) {
				return []core.Release{{ID: "own"}}, nil
			})
			got <- out
		}()
		<-wc.waiting
		close(release)
		<-done
		out := <-got
		if leader.Incomplete() || leaderGather.Incomplete() {
			t.Fatalf("leader error %v: the leader's coverage or gather changed", leaderErr)
		}
		switch {
		case leaderErr == nil && (len(out) != 1 || out[0].ID != "leader" || !follower.Incomplete() || !followerGather.Incomplete()):
			t.Fatalf("follower got %v, incomplete %v, gather incomplete %v; want the shared releases, both incomplete", out, follower.Incomplete(), followerGather.Incomplete())
		case leaderErr != nil && (len(out) != 1 || out[0].ID != "own" || follower.Incomplete() || followerGather.Incomplete()):
			t.Fatalf("after a cancelled leader the waiter got %v, incomplete %v, gather incomplete %v; want its own releases, both complete", out, follower.Incomplete(), followerGather.Incomplete())
		}
	}
}
