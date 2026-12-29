package playback

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// restingEngine refuses the good copy while the account rests. The other one never opens.
type restingEngine struct {
	core.Engine
	until time.Time
}

func (e restingEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	if id == "hangs" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if time.Now().Before(e.until) {
		return nil, fmt.Errorf("backing off: %w", core.ErrSourceResting)
	}
	return e.Engine.Open(ctx, id, nzb)
}

// A copy that hangs makes the account rest, and then the good copy is refused too. Play
// waits once for that rest if it ends in time, instead of ending in an error.
func TestPlayWaitsForAnAccountThatRests(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name  string
		rests time.Duration
		again time.Duration // it rests once more after the first time
		plays bool
		took  time.Duration
		waits int
	}{
		{"no rest", 0, 0, true, 4 * s, 0},
		{"a short rest", 7 * s, 0, true, 7 * s, 1},
		{"it rests again", 7 * s, 5 * s, false, 7 * s, 1},
		{"it rests for longer than there is time", 60 * s, 0, false, 4 * s, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				var waits int
				h := newBubbleHarness(t, []*fakeRelease{mkv("hangs", 20_000, time.Minute), mkv("good", 20_000, time.Minute)}, []string{"hangs", "good"}, func(h *harness, _ *Options) {
					h.testEngine = &contextEngine{restingEngine{h.engine, began.Add(tc.rests + tc.again)}}
				})
				h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) { return []byte("nzb-" + r.ID), nil }
				h.m.deps.WaitSourceRest = func(ctx context.Context) bool {
					waits++
					end := began.Add(tc.rests)
					if last, ok := ctx.Deadline(); !ok || end.After(last) || !time.Now().Before(end) {
						return false
					}
					time.Sleep(time.Until(end))
					return true
				}
				caps := defaultCaps("rest")
				caps.Protocol = "vela"
				ps, err := h.m.PrepareSurfaceWithin(core.WithExplicitPlay(t.Context()), time.Minute, owner, movieKey, caps, "", false)
				if took := time.Since(began); tc.plays != (err == nil) || err == nil && ps.Resolution.Release.ID != "good" || took != tc.took || waits != tc.waits {
					t.Fatalf("Play = %+v, %v after %s and %d waits; want it to play %t after %s and %d", ps, err, took, waits, tc.plays, tc.took, tc.waits)
				}
				h.m.mu.Lock()
				defer h.m.mu.Unlock()
				if _, marked := h.m.stalePrefers[stalePreferKey{movieKey, "good"}]; marked {
					t.Fatal("the good copy is marked although only the account rested")
				}
			})
		})
	}
}
