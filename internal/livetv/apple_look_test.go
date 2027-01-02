package livetv

import (
	"cmp"
	"log/slog"
	"testing"
	"time"
)

// An Apple player's list gets the reconnect screen for a look at which it would find
// nothing new or run dry, not between two looks while the provider goes on sending.
func TestTheReconnectScreenComesOnlyForALookThatNeedsIt(t *testing.T) {
	const target = 2 * time.Second
	for name, tc := range map[string]struct {
		look    time.Duration
		looks   []time.Duration // after the start
		pieces  int             // that come at this time, or 3 s after the start
		at      time.Duration
		stalled bool
		screen  time.Duration // since the start
	}{
		"Plex, nothing new":                {look: plexAppleLook, looks: []time.Duration{0}, screen: 5500 * time.Millisecond},
		"Plex, too little new":             {look: plexAppleLook, looks: []time.Duration{0}, pieces: 1, screen: 5500 * time.Millisecond},
		"Plex, enough new for two looks":   {look: plexAppleLook, looks: []time.Duration{0, plexAppleLook}, pieces: 3, screen: 11500 * time.Millisecond},
		"Plex, the provider stops sending": {look: plexAppleLook, looks: []time.Duration{0}, stalled: true, screen: 2000 * time.Millisecond},
		"two apps on one channel":          {look: plexAppleLook, looks: []time.Duration{0, time.Second}, screen: 2500 * time.Millisecond},
		"other app, nothing new":           {looks: []time.Duration{0, target, 3 * time.Second, 4 * time.Second}, screen: 2500 * time.Millisecond},
		"other app, one new piece":         {looks: []time.Duration{0, 3500 * time.Millisecond}, pieces: 1, at: time.Second, screen: 5 * time.Second},
		"nobody looks":                     {look: plexAppleLook, screen: 2500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			began := time.Unix(1_000_000, 0)
			clock := began
			tl := newOwnedTimeline("look", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 12*time.Second,
				func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
			tl.inputHealth = func() (UpstreamHealth, bool) {
				return UpstreamHealth{Kind: "ts", Stalled: tc.stalled, Failed: tc.stalled}, true
			}
			tl.setRelayOutputDeadline(false, true, false)
			tl.leavesStill.Store(true)
			tl.look = tc.look
			tl.expectStart(4, target)
			for range 4 {
				tl.ingest(&ownedSegment{ext: "ts", dur: target})
			}
			looks := tc.looks
			for ; clock.Sub(began) < 12*time.Second; clock = clock.Add(100 * time.Millisecond) {
				at := clock.Sub(began)
				if at == cmp.Or(tc.at, 3*time.Second) {
					for range tc.pieces {
						tl.ingest(&ownedSegment{ext: "ts", dur: target})
					}
				}
				if len(looks) > 0 && at == looks[0] {
					tl.render(func(int64, string) string { return "x" }, func(string) string { return "" })
					looks = looks[1:]
				}
				tl.mu.Lock()
				tl.tickLocked(clock)
				n := tl.slateSegments
				tl.mu.Unlock()
				if n > 0 {
					if at != tc.screen {
						t.Fatalf("the reconnect screen came after %v, want %v", at, tc.screen)
					}
					return
				}
			}
			t.Fatal("no reconnect screen")
		})
	}
}
