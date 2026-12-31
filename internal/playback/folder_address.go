package playback

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	addressPatienceMin = 3 * time.Second // also after a jump, when the player has nothing
	addressPatienceMax = 5 * time.Second
)

// addressPatience is how long the player of g can wait for the web address of
// the folder before the play goes on from it. It is zero until there was a
// picture: the start has a shorter limit of its own.
func (m *Manager) addressPatience(g *generation) time.Duration {
	s := g.sess
	s.mu.Lock()
	beforePicture := s.exp.pictureAt.IsZero() && (!s.caps.NoPlaybackTelemetry || !s.startupReady)
	s.mu.Unlock()
	if beforePicture {
		return 0
	}
	_, reserve, known := m.repairHorizon(g, core.RepairEvent{Offset: -1})
	if !known || reserve <= 0 {
		return addressPatienceMin
	}
	// The folder needs a moment as well.
	return min(max(reserve-3*time.Second, addressPatienceMin), addressPatienceMax, reserve)
}

// leaveAddress sends a play that suffers from the web address of its folder back
// to the folder's file, instead of looking for another copy: this one is well. It
// reports false if the film isn't read from the address.
func (m *Manager) leaveAddress(s *session, g *generation) bool {
	film, ok := g.src.(core.AddressSource)
	if !ok || !film.ReadsAddress() {
		return false
	}
	film.LeaveAddress()
	s.mu.Lock()
	g.stallTimes = [3]time.Time{}
	s.mu.Unlock()
	s.resetSpeed(m.now(), m.opts.SpeedGrace)
	return true
}
