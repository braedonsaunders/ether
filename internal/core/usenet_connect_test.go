package core

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestWithUsenetHealthTimeoutExcludesConnectionSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := WithUsenetHealthTimeout(t.Context(), 60*time.Millisecond, nil)
		defer cancel()

		finish := BeginUsenetConnect(ctx)
		if _, hasDL := ctx.Deadline(); hasDL {
			t.Fatal("health deadline exposed while connection setup is active")
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if err := ctx.Err(); err != nil {
			t.Fatalf("health deadline expired during connection setup: %v", err)
		}
		finish()

		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) != 60*time.Millisecond {
			t.Fatalf("post-connect health deadline not preserved: ok=%v rem=%v", ok, time.Until(dl))
		}
		connected := time.Now()
		<-ctx.Done()
		if took := time.Since(connected); took != 60*time.Millisecond || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("check ended after %v with %v, want DeadlineExceeded after 60ms", took, ctx.Err())
		}
	})
}

func TestWithUsenetHealthTimeoutHonorsParentCancellationDuringConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancelParent()

		ctx, cancel := WithUsenetHealthTimeout(parent, time.Second, nil)
		defer cancel()

		finish := BeginUsenetConnect(ctx)
		defer finish()

		start := time.Now()
		<-ctx.Done()
		if took := time.Since(start); took != 40*time.Millisecond || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("connect wait ended after %v with %v, want the parent's DeadlineExceeded after 40ms", took, ctx.Err())
		}
	})
}

// The time limit of a check ends every step inside it. Those steps must say
// that time ran out: "cancelled" means that the viewer left.
func TestUsenetHealthLimitReachesInnerContextsAsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wrap := map[string]func(context.Context) (context.Context, context.CancelFunc){
			"check": func(ctx context.Context) (context.Context, context.CancelFunc) {
				return WithUsenetHealthTimeout(ctx, time.Second, nil)
			},
			"whole press": func(ctx context.Context) (context.Context, context.CancelFunc) {
				return WithLocalStartupTimeout(WithLocalStartupWait(ctx), time.Second, nil)
			},
			"extended check": func(ctx context.Context) (context.Context, context.CancelFunc) {
				candidate, stop := WithUsenetHealthTimeout(ctx, time.Second, nil)
				work, cancel := ObfuscatedHealthContext(WithObfuscatedHealthBudget(ctx, candidate, time.Now().Add(time.Minute), nil))
				return work, func() { cancel(); stop() }
			},
		}
		for name, wrap := range wrap {
			for _, viewerLeft := range []bool{false, true} {
				viewer, leave := context.WithCancel(t.Context())
				check, cancel := wrap(viewer)
				inner, stopInner := context.WithCancel(context.WithValue(check, usenetConnectKey{}, nil))
				want := context.DeadlineExceeded
				if viewerLeft {
					want = context.Canceled
					leave()
				}
				<-inner.Done()
				if inner.Err() != want || check.Err() != want {
					t.Errorf("%s, viewer left %v: inner step ended with %v, check with %v, want %v", name, viewerLeft, inner.Err(), check.Err(), want)
				}
				stopInner()
				cancel()
				leave()
			}
		}
	})
}

// A limit may be made while its parent is ending. It ends with it.
func TestTimeLimitMadeWhileParentEnds(t *testing.T) {
	for range 20_000 {
		parent, leave := context.WithCancel(t.Context())
		outer, cancelOuter := WithUsenetHealthTimeout(parent, time.Hour, nil)
		go leave()
		limit, cancel := WithUsenetHealthTimeout(context.WithValue(outer, usenetConnectKey{}, nil), time.Hour, nil)
		<-limit.Done()
		if limit.Err() != context.Canceled {
			t.Fatalf("limit ended with %v", limit.Err())
		}
		cancel()
		cancelOuter()
	}
}
