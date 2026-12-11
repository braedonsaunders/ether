package resolver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// GraceFor lets a pair of candidates wait longer than the default grace: a
// ready backup does not overtake a slower lead until that longer grace ends.
func TestRankedWindowGraceForHoldsLeadLonger(t *testing.T) {
	run := func(t *testing.T, leadTakes time.Duration) (winner int, elapsed time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			out := RunRankedWindow(context.Background(), RankedWindowConfig[int]{
				Count: 2,
				Grace: 2 * time.Second,
				GraceFor: func(lead, other int) time.Duration {
					return 8 * time.Second
				},
				Run: func(ctx context.Context, i int, _ bool) int {
					d := time.Duration(0)
					if i == 0 {
						d = leadTakes
					}
					select {
					case <-time.After(d):
					case <-ctx.Done():
					}
					return i
				},
				Succeeded: func(int) bool { return true },
			})
			winner, elapsed = out.Winner, time.Since(start)
		})
		return
	}
	if w, el := run(t, 5*time.Second); w != 0 || el != 5*time.Second {
		t.Fatalf("slow lead: winner=%d after %s, want lead after 5s", w, el)
	}
	if w, el := run(t, time.Hour); w != 1 || el != 8*time.Second {
		t.Fatalf("hung lead: winner=%d after %s, want backup after 8s", w, el)
	}
}
