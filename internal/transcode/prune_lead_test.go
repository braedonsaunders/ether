package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// A copy resuming from a throttle pause can publish far past the window in
// one poll before the throttle pauses it again. The far-ahead eviction then
// deleted the end of that batch: holes inside the paused run's lead that it
// would not write again (lab: published to 148, holes from 121; field:
// Rings of Power restarts at 687 and 761 after subtitle 687/761 stalled).
func TestPruneKeepsTheCurrentRunsLead(t *testing.T) {
	fr := newFakeRunner()
	fr.segDelay = time.Millisecond
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(24*time.Second, 2*time.Minute, 3*time.Minute), withPollInterval(400*time.Millisecond))
	s := startSession(t, m, remuxRequest(t, "prune-lead", time.Hour))
	if r := get(t, s, 0); r.Code != 200 {
		t.Fatalf("segment 0: %d", r.Code)
	}
	waitFor(t, "a lead batch past the far-ahead window", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur != nil && s.cur.maxDone > s.lastReq+2*s.aheadLimit()+8
	})
	for n := 1; n <= 3; n++ {
		if r := get(t, s, n); r.Code != 200 {
			t.Fatalf("segment %d: %d", n, r.Code)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Up to the disk ceiling (pruneLocked), from the earliest playhead a
	// prune ran at (segment 0).
	for n := s.lastReq; n <= min(s.cur.maxDone, 2*(2*s.aheadLimit()+8)); n++ {
		if !s.done[0][n] {
			t.Fatalf("segment %d evicted inside the current run's lead (playhead %d, head %d)", n, s.lastReq, s.cur.maxDone)
		}
	}
}
