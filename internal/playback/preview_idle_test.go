package playback

import (
	"testing"
	"time"
)

// Reading a seek preview on a prepared source is not viewer activity. It
// must neither reset the idle clock nor keep the source open after stop.
func TestPreviewReadDoesNotKeepPreparedSourceAlive(t *testing.T) {
	for _, end := range []string{"idle", "stop", "opened then idle"} {
		t.Run(end, func(t *testing.T) {
			h, ps, _ := inputHarness(t)
			if end == "opened then idle" && !h.m.MarkSurfaceOpened(ps.ID) {
				t.Fatal("could not open prepared source")
			}
			s := h.m.lookup(ps.ID)
			s.mu.Lock()
			active, read := s.lastActive, s.lastRead
			s.mu.Unlock()
			h.clock.Advance(90 * time.Second)
			if b, err := h.m.readPreviewSpan(t.Context(), s.current(), 0, 32); err != nil || len(b) != 32 {
				t.Fatalf("preview read %d bytes: %v", len(b), err)
			}
			s.mu.Lock()
			changed := s.lastActive != active || s.lastRead != read
			s.mu.Unlock()
			if changed {
				t.Fatal("preview changed viewer activity")
			}
			if end == "stop" {
				h.m.Stop(ps.ID)
			} else {
				h.clock.Advance(90 * time.Second)
				h.m.expire()
			}
			if _, ok := h.m.Session(ps.ID); ok {
				t.Fatal("preview retained prepared source")
			}
		})
	}
}
