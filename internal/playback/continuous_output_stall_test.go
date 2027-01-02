package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// continuousHLS is a conversion the player reads as one long response.
type continuousHLS struct{ *fakeHLS }

func (continuousHLS) ContinuousOutput() bool { return true }

// A player reading one long response resumes it at a byte offset. Another
// release has other bytes there, so a switch for a stall ends the play.
// A source that is measurably too slow is still replaced.
func TestRepeatedStallsKeepTheReleaseOfAContinuousOutput(t *testing.T) {
	for _, tc := range []struct {
		name       string
		continuous bool
		fetch      time.Duration // to read 1 MB; the film needs 4 MB a second
		switches   bool
	}{
		{"one response, source keeps up", true, 25 * time.Millisecond, false},
		{"one response, slow source", true, 2 * time.Second, true},
		{"segments, source keeps up", false, 25 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const dur = 100 * time.Second
			h := newHarness(t, []*fakeRelease{mkv("HIGH", 400_000_000, dur), mkv("LOW", 100_000_000, dur)}, []string{"HIGH", "LOW"}, func(_ *harness, o *Options) {
				speedOpts(o)
			})
			ps := h.prepare(owner, movieKey, "cast")
			s := h.m.lookup(ps.ID)
			fake := h.tr.addHLS(ps.ID)
			var hls core.HLSSession = fake
			if tc.continuous {
				hls = continuousHLS{fake}
			}
			h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
			h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})
			first := s.current()
			for range 4 {
				h.clock.Advance(12 * time.Second)
				now := h.clock.Now()
				feedFetches(s, 8, 1_000_000, tc.fetch, now)
				s.mu.Lock()
				s.exp.events++
				s.mu.Unlock()
				h.m.checkSpeed(s, now)
			}
			switched := first.backgroundFailover.Load() || s.current() != first
			if switched != tc.switches {
				t.Fatalf("switched = %v, want %v", switched, tc.switches)
			}
			if tc.switches {
				eventually(t, "the switch to LOW", func() bool { return s.current().releaseID() == "LOW" })
			}
		})
	}
}
