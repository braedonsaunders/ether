package itemtotal

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// Twenty people who open the same list start one count, and a count that takes
// too long goes on when they have their page.
func TestOneCountServesEverybody(t *testing.T) {
	var k Kept
	k.Patience = time.Millisecond
	var counts atomic.Int64
	release := make(chan struct{})
	count := func(ctx context.Context) (int, error) {
		counts.Add(1)
		select {
		case <-release:
			return 7000, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	var all sync.WaitGroup
	for range 20 {
		all.Go(func() {
			if _, _, ok := k.Exact(t.Context(), "list", "one", true, count); ok {
				t.Error("a total before anybody counted")
			}
		})
	}
	all.Wait()
	// A later page never waits.
	k.Patience = time.Hour
	if _, _, ok := k.Exact(t.Context(), "list", "one", false, count); ok {
		t.Error("a later page had a total before anybody counted")
	}
	close(release)
	total, current, ok := k.Exact(t.Context(), "list", "one", true, count)
	if total != 7000 || !current || !ok {
		t.Fatalf("%d (current %t, there %t), want 7000", total, current, ok)
	}
	if n := counts.Load(); n != 1 {
		t.Fatalf("%d counts, want one for everybody", n)
	}
}

// A frontend that tells a whole library's total itself doesn't have it counted twice.
func TestATotalToldElsewhereIsNotCounted(t *testing.T) {
	var k Kept
	ctx := core.WithItemTotalTold(t.Context())
	if _, _, ok := k.Exact(ctx, "list", "one", true, func(context.Context) (int, error) {
		t.Error("counted")
		return 0, nil
	}); ok {
		t.Error("a total that nobody counted")
	}
}

// Whoever opens a list for the first time gets its number while other lists are
// counted behind their pages.
func TestAWaitingPageStandsBehindNoOtherCount(t *testing.T) {
	k := Kept{Patience: time.Hour, Rest: time.Nanosecond}
	release := make(chan struct{})
	held := make(chan struct{}, 8)
	hold := func(ctx context.Context) (int, error) {
		held <- struct{}{}
		<-release
		return 8000, nil
	}
	quick := func(context.Context) (int, error) { return 7000, nil }
	for i := range places {
		list := fmt.Sprint("known ", i)
		if _, _, ok := k.Exact(t.Context(), list, "one", true, quick); !ok {
			t.Fatal("no number")
		}
		if total, current, ok := k.Exact(t.Context(), list, "two", true, hold); total != 7000 || current || !ok {
			t.Fatalf("%d (current %t, there %t), want the known 7000", total, current, ok)
		}
		<-held
	}
	if total, _, ok := k.Exact(t.Context(), "new", "one", true, quick); total != 7000 || !ok {
		t.Errorf("%d (%t) behind recounts, want 7000", total, ok)
	}
	close(release)
}

// The same while two counts run that took too long.
func TestAWaitingPageStandsBehindNoSlowCount(t *testing.T) {
	k := Kept{Patience: time.Millisecond}
	release, held := make(chan struct{}), make(chan struct{}, 8)
	hold := func(ctx context.Context) (int, error) {
		held <- struct{}{}
		<-release
		return 8000, nil
	}
	quick := func(context.Context) (int, error) { return 7000, nil }
	for i := range places {
		if _, _, ok := k.Exact(t.Context(), fmt.Sprint("slow ", i), "one", true, hold); ok {
			t.Fatal("a number before it was counted")
		}
		<-held
	}
	for ok := false; !ok; { // as soon as they have made way
		k.mu.Lock()
		k.totals.Remove("new")
		k.mu.Unlock()
		_, _, ok = k.Exact(t.Context(), "new", "one", true, quick)
	}
	close(release)
}

// A later page of a list that nobody has counted gets the number, too.
func TestALaterPageGetsTheNumber(t *testing.T) {
	k := Kept{Patience: time.Hour}
	if total, current, ok := k.Exact(t.Context(), "list", "one", false, func(context.Context) (int, error) { return 7000, nil }); total != 7000 || !current || !ok {
		t.Errorf("%d (current %t, there %t), want 7000", total, current, ok)
	}
}

// A count that failed or took long is not begun again with every page.
func TestASlowCountRests(t *testing.T) {
	k := Kept{Patience: time.Hour}
	counts := 0
	fail := func(context.Context) (int, error) { counts++; return 0, errors.New("too slow") }
	for range 3 {
		if _, _, ok := k.Exact(t.Context(), "list", "one", true, fail); ok {
			t.Error("a number from a count that failed")
		}
	}
	if counts != 1 {
		t.Errorf("begun %d times", counts)
	}
	k.mu.Lock()
	k.totals.Add("slow", keptTotal{total: 7000, state: "one", counted: time.Now().Add(-5 * time.Minute), took: time.Minute})
	k.mu.Unlock()
	if total, current, ok := k.Exact(t.Context(), "slow", "two", true, fail); total != 7000 || current || !ok || counts != 1 || k.reads.Has("slow") {
		t.Errorf("%d (current %t, there %t), %d counts; a count of one minute rests for ten", total, current, ok, counts)
	}
}

// An answer that was finished before the number was there is not served again when it is.
func TestAKeptAnswerGoesWhenTheNumberComes(t *testing.T) {
	k := Kept{Patience: time.Millisecond}
	release := make(chan struct{})
	count := func(context.Context) (int, error) { <-release; return 7000, nil }
	ask := func() (*responseexpiry.Expiry, bool) {
		ctx, answer := responseexpiry.Track(t.Context(), nil)
		_, _, ok := k.Exact(ctx, "list", "one", true, count)
		return answer, ok
	}
	early, ok := ask()
	if ok || len(early.Checks()) == 0 || !early.Checks().Valid(t.Context()) {
		t.Fatalf("a number (%t) before it was counted, %d checks", ok, len(early.Checks()))
	}
	close(release)
	k.Patience = time.Hour
	late, ok := ask()
	if !ok || !late.Checks().Valid(t.Context()) || early.Checks().Valid(t.Context()) {
		t.Errorf("the number is there (%t): the late answer may be kept (%t), the early one not (%t)", ok, late.Checks().Valid(t.Context()), early.Checks().Valid(t.Context()))
	}
}
