package itemtotal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// A page that finds no number just before the count of another page ends takes that one.
func TestACountThatJustEndedServes(t *testing.T) {
	k := Kept{Patience: time.Hour}
	ctx := core.WithPlaceBack(t.Context(), func() {
		// It has looked, and has not asked yet.
		k.mu.Lock()
		k.totals.Add("list", keptTotal{total: 7000, state: "one", counted: time.Now()})
		k.mu.Unlock()
	})
	k.get("list") // makes the store
	total, current, ok := k.Exact(ctx, "list", "one", true, func(context.Context) (int, error) {
		t.Error("counted again")
		return 7000, nil
	})
	if total != 7000 || !current || !ok {
		t.Errorf("%d (current %t, there %t), want 7000", total, current, ok)
	}
}

// On a slow disk a count can take far longer than the pages that ask for it. It is made
// once, and the first page after it tells the number.
func TestALongCountIsMadeOnce(t *testing.T) {
	for _, takes := range []time.Duration{20 * time.Second, 90 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			var k Kept
			counts := 0
			ask := func() (int, bool, bool, time.Duration) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				begun := time.Now()
				total, current, ok := k.Exact(ctx, "list", "one", true, func(ctx context.Context) (int, error) {
					counts++
					select {
					case <-time.After(takes):
						return 76102, nil
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				})
				return total, current, ok, time.Since(begun)
			}
			begun := time.Now()
			for time.Since(begun) < takes-4*time.Second {
				if total, _, ok, waited := ask(); ok || waited != patience {
					t.Fatalf("%d (there %t) after %v, want none after %v", total, ok, waited, patience)
				}
			}
			time.Sleep(4 * time.Second)
			synctest.Wait()
			if total, current, ok, waited := ask(); total != 76102 || !current || !ok || waited != 0 || counts != 1 {
				t.Errorf("%v: %d (current %t, there %t) after %v and %d counts, want the number at once after one", takes, total, current, ok, waited, counts)
			}
		})
	}
}

// The owner's first page in Infuse would tell the size of the whole library without the
// number, so it waits longer than others, but never so long that the request ends first.
func TestTheOwnersFirstPageWaitsLonger(t *testing.T) {
	for name, tc := range map[string]struct {
		owner, later bool
		spent, count time.Duration
		waited       time.Duration
		told         bool
	}{
		"quick":                         {owner: true, count: time.Second, waited: time.Second, told: true},
		"after five seconds":            {owner: true, count: 5 * time.Second, waited: 5 * time.Second, told: true},
		"too slow":                      {owner: true, count: time.Minute, waited: 10 * time.Second},
		"too slow, little time is left": {owner: true, spent: 6 * time.Second, count: time.Minute, waited: 5 * time.Second},
		"too slow, no time is left":     {owner: true, spent: 12 * time.Second, count: time.Minute, waited: 3 * time.Second},
		"somebody else":                 {count: 5 * time.Second, waited: 3 * time.Second},
		"a later page":                  {owner: true, later: true, count: 5 * time.Second, waited: 3 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var k Kept
				counts := 0
				count := func(context.Context) (int, error) {
					counts++
					time.Sleep(tc.count)
					return 7000, nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				if tc.owner {
					ctx = core.WithFirstPageItemTotal(ctx)
				}
				time.Sleep(tc.spent)
				begun := time.Now()
				total, _, ok := k.Exact(ctx, "list", "one", !tc.later, count)
				if waited := time.Since(begun); waited != tc.waited || ok != tc.told || ok && total != 7000 {
					t.Errorf("%d (there %t) after %v, want one (%t) after %v", total, ok, waited, tc.told, tc.waited)
				}
				time.Sleep(time.Minute)
				if total, _, ok := k.Exact(t.Context(), "list", "one", true, count); total != 7000 || !ok || counts != 1 {
					t.Errorf("%d (there %t) the next time after %d counts, want 7000 after one", total, ok, counts)
				}
			})
		})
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
	k := Kept{Patience: time.Hour, Rest: -1} // none: Windows' clock stands still for half a millisecond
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
	var log strings.Builder
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	k := Kept{Patience: time.Hour, Rest: time.Hour}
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
	if text := log.String(); strings.Count(text, "could not be counted") != 1 || !strings.Contains(text, "list=list") || !strings.Contains(text, "too slow") {
		t.Errorf("the log doesn't tell once which list: %q", text)
	}
	log.Reset()
	if k.Exact(t.Context(), "movies, rules: 2|digest", "one", true, fail); !strings.Contains(log.String(), `list="movies, rules: 2"`) || strings.Contains(log.String(), "digest") {
		t.Errorf("the log doesn't tell in words which list: %q", log.String())
	}
	counts, k.Rest = 1, 0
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

// A count that fails has read a part into memory, so the next try comes after as long as it
// took, and later each time it fails again. A total from before stays meanwhile.
func TestACountThatFailsIsTriedAgainSooner(t *testing.T) {
	for name, before := range map[string]bool{"without a total": false, "with one from before": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var k Kept
				counts, broken := 0, false
				count := func(ctx context.Context) (int, error) {
					counts++
					if !broken {
						return 7000, nil
					}
					<-ctx.Done()
					return 0, ctx.Err()
				}
				ask := func(state string) (total int, ok bool) {
					total, _, ok = k.Exact(t.Context(), "list", state, true, count)
					return total, ok
				}
				if before {
					ask("one")
					time.Sleep(2 * rest)
				}
				broken, counts = true, 0
				for tries, rested := range []time.Duration{limit, 2 * limit, 4 * limit, 8 * limit, restTimes * limit, restTimes * limit} {
					if total, ok := ask("two"); ok != before || ok && total != 7000 {
						t.Fatalf("%d, there %t", total, ok)
					}
					time.Sleep(limit)
					synctest.Wait()
					if counts != tries+1 {
						t.Fatalf("%d counts after try %d", counts, tries+1)
					}
					time.Sleep(rested - time.Second - 2*patience)
					ask("two")
					synctest.Wait()
					if counts != tries+1 {
						t.Errorf("counted again before %v were over", rested)
					}
					time.Sleep(2*patience + 2*time.Second)
				}
				broken = false
				ask("two")
				synctest.Wait()
				if total, ok := ask("two"); !ok || total != 7000 {
					t.Errorf("%d, there %t after a count that ended", total, ok)
				}
			})
		})
	}
}
