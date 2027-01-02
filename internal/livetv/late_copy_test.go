package livetv

import (
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"
)

// A copied channel whose provider has a full picture only every ten seconds is no
// broken one. The reconnect screen stays away as long as a copied segment may last, and
// the playlist moves in between: ExoPlayer ends the playback once it has found the same
// playlist for 3.5 targets.
func TestALateCopyGetsNoReconnectScreenWhileTheProviderSends(t *testing.T) {
	sending := UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, StallAfter: tapStallAfter, DataAge: 50 * time.Millisecond}
	silent := sending
	silent.Connected, silent.Stalled, silent.DataAge = false, true, tapStallAfter
	for _, tc := range []struct {
		name          string
		target, late  int // seconds
		listed        int
		health        UpstreamHealth
		apple, encode bool
		card          time.Duration // when the reconnect screen comes; 0 never
	}{
		{"target 2 s", 2, 13, 8, sending, false, false, 0},
		{"target 3 s", 3, 13, 8, sending, false, false, 0},
		{"target 4 s", 4, 13, 8, sending, false, false, 0},
		{"target 6 s", 6, 17, 8, sending, false, false, 0},
		{"no end", 3, 30, 8, sending, false, false, copyCutWait},
		{"no end, target 6 s", 6, 30, 8, sending, false, false, 18 * time.Second},
		{"only just begun", 3, 13, 3, sending, false, false, 9 * time.Second},
		{"four listed, target 2 s", 2, 13, 4, sending, false, false, 11 * time.Second},
		{"five listed, target 2 s", 2, 13, 5, sending, false, false, 0},
		{"Apple's player", 3, 13, 8, sending, true, false, 3750 * time.Millisecond},
		{"converted", 3, 13, 8, sending, false, true, 9 * time.Second},
		{"silent", 3, 13, 8, silent, false, false, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := time.Unix(1_000_000, 0)
			target := time.Duration(tc.target) * time.Second
			tl := newOwnedTimeline("late", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 0,
				func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
			health := sending
			tl.inputHealth = func() (UpstreamHealth, bool) { return health, true }
			tl.setRelayOutputDeadline(false, !tc.encode, false)
			if tc.encode {
				tl.setRelayOutputDeadline(true, false, false)
			}
			tl.leavesStill.Store(tc.apple)
			tl.expectStart(1, target)
			for range tc.listed {
				tl.ingest(&ownedSegment{ext: "ts", dur: target})
				clock = clock.Add(target)
			}
			clock = clock.Add(-target)
			health = tc.health
			list := func() string {
				_, segs := parseOwned(t, tl.render(func(seq int64, _ string) string { return strconv.FormatInt(seq, 10) }, func(name string) string { return name }))
				if n := len(segs); n < min(tc.listed, lateListKeeps) {
					t.Fatalf("only %d segments are listed", n)
				}
				return fmt.Sprint(segs[0].seq, len(segs))
			}
			// The player looks again after a target, or after half of one when the
			// playlist was the same.
			began, last := clock, list()
			changed, next := clock, clock.Add(target)
			for ; clock.Before(began.Add(time.Duration(tc.late) * time.Second)); clock = clock.Add(50 * time.Millisecond) {
				tl.tickLocked(clock)
				if tl.slateSegments > 0 {
					if at := clock.Sub(began); tc.card == 0 || at < tc.card || at > tc.card+300*time.Millisecond {
						t.Fatalf("the reconnect screen came after %s, want %s", at, tc.card)
					}
					return
				}
				if clock.Before(next) {
					continue
				}
				if now := list(); now != last {
					last, changed, next = now, clock, clock.Add(target)
				} else if next = clock.Add(target / 2); !tc.apple && clock.Sub(changed) > 7*target/2 {
					t.Fatalf("the player gives up %s after the last segment", clock.Sub(began))
				}
			}
			if tc.card != 0 {
				t.Fatal("the reconnect screen did not come")
			}
			tl.ingest(&ownedSegment{ext: "ts", dur: target})
			if end := tl.window[len(tl.window)-1]; end.disc || end.seq != int64(tc.listed) {
				t.Fatalf("the late segment is listed as %d, discontinuity %t", end.seq, end.disc)
			}
		})
	}
}
