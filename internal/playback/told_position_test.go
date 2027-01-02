package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A start and a stop say nothing about where the player is; everything between does.
func TestAnAppHasToldItsPosition(t *testing.T) {
	for _, app := range []core.Protocol{"plex", "jellyfin", "emby", "silo", "vela"} {
		t.Run(string(app), func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Hour)}, []string{"A"})
			s := h.m.lookup(h.prepare(owner, movieKey, "tv").ID)
			s.caps.Protocol = app
			told := func() bool { return s.snapshot(h.clock.Now()).Experience.PositionTold }
			h.m.NotePlayRequest(s.id, h.clock.Now())
			if told() {
				t.Fatal("told by a request")
			}
			report := func(at time.Duration, state string, started bool) {
				h.clock.Advance(time.Second)
				h.m.applyPlaybackProgress([]*session{s}, s, at, state, started, nil)
			}
			report(0, "playing", true)
			report(time.Minute, "stopped", false)
			if told() {
				t.Fatal("told by a start and a stop")
			}
			report(2*time.Minute, "playing", false)
			if !told() {
				t.Fatal("a report while it plays is a position")
			}
		})
	}
}
