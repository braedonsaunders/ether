package playback

import (
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Previews of parts that nobody has watched ask the film's service beside the
// play. They wait until every play on the server is well and this one has
// shown that its source is faster than the film.

const (
	spareWatched   = 30 * time.Second // of smooth playing before the first read
	spareAfter     = 2 * time.Minute  // after a stall
	spareBlocked   = 2 * time.Second  // a read of a play that waits longer is in trouble
	spareSpeed     = 1.25             // times the film's own rate
	spareSpeedSpan = 6 * time.Second  // of delivery that says how fast the source is
)

// SpareReadReady reports that nothing on this server would miss one request to
// the service of the title behind input. Ask again before each.
func (m *Manager) SpareReadReady(input string) bool {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return false
	}
	defer g.release()
	src, ok := g.src.(core.SpareReader)
	return ok && m.playsAreWell(g) && src.SpareReady()
}

// playsAreWell reports that no play on the server is short of anything, and
// that the one of g could do without its source for a moment.
func (m *Manager) playsAreWell(g *generation) bool {
	reports, ok := g.src.(core.SourceDeliveryReporter)
	film := mediaBps(g.infoSnapshot(), g.src.Size())
	if !ok || film <= 0 {
		return false
	}
	delivery, now := reports.SourceDelivery(), m.now()
	m.mu.Lock()
	opening := m.pendingN > 0 || m.pendingVersionSwitches > 0
	sessions := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	return !opening && !slices.ContainsFunc(sessions, func(s *session) bool { return s.needsItsSource(now) }) &&
		g.sess.couldWait(g, now, delivery, film)
}

// needsItsSource reports a play that starts, has just skipped, waits, or did
// so lately. One without a byte has yet to start, whatever its age.
func (s *session) needsItsSource(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stoppedBySurface || s.awayReleased || !s.stopAt.IsZero() {
		return false
	}
	g := s.cur
	if g == nil || s.bytes.Load() == 0 && !s.redirect.delivered() {
		return true
	}
	if s.viewerState == "paused" || s.viewerState == "stopped" {
		return false
	}
	last := g.stallTimes[len(g.stallTimes)-1]
	if s.viewerState == "buffering" || !s.exp.bufferingSince.IsZero() || s.exp.stalled || !last.IsZero() && now.Sub(last) < spareAfter ||
		now.Before(s.directFillUntil) || g.deadRead.Load() != nil {
		return true
	}
	if read := g.reads.oldest(now); read != nil && now.Sub(read.start) >= spareBlocked {
		return true
	}
	s.speedMu.Lock()
	defer s.speedMu.Unlock()
	return now.Before(s.graceUntil) || s.slowChecks > 0 || !s.slowBlockedSince.IsZero() || s.deliverySlowChecks.slowChecks > 0
}

// couldWait reports a viewer who watches g through Ether from a source that is
// faster than the film. A player that reads from the service itself has bytes
// that nobody here can see.
func (s *session) couldWait(g *generation, now time.Time, delivery core.SourceDelivery, film float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != g || !s.readAheadHolderLocked() || s.viewerState != "playing" || now.Sub(s.viewerAt) > viewerReportGap ||
		s.viewing.watched < spareWatched || s.redirect.delivered() {
		return false
	}
	s.speedMu.Lock()
	defer s.speedMu.Unlock()
	s.delivery.record(delivery, now)
	base := s.delivery.samples[0]
	if now.Sub(base.at) < spareSpeedSpan {
		return false
	}
	// What came in the time in which something was asked for. A play whose
	// film is all here for now asks for nothing, which is as good as a fast
	// source; one that waits without asking has a read that waits.
	return float64(delivery.Bytes-base.bytes) >= spareSpeed*film*(delivery.Busy-base.busy).Seconds()
}
