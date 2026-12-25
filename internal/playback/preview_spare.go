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

// playsAreWell reports that every play on the server is proved well, and that
// the one of g could do without its source for a moment.
func (m *Manager) playsAreWell(g *generation) bool {
	reports, ok := g.src.(core.SourceDeliveryReporter)
	film := mediaBps(g.infoSnapshot(), g.src.Size())
	if !ok || film <= 0 {
		return false
	}
	delivery, now := reports.SourceDelivery(), m.now()
	m.mu.Lock()
	// How a viewer of Live TV fares cannot be seen from here.
	unknown := m.pendingN > 0 || m.pendingVersionSwitches > 0 || len(m.externalGroups) > 0
	sessions := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	return !unknown && !slices.ContainsFunc(sessions, func(s *session) bool { return !m.isWell(s, now) }) &&
		g.sess.couldWait(g, now, delivery, film)
}

// isWell reports that a play has ended, or that everything that can be seen of
// it says that it runs: its player reports, got its film from here for a while,
// has not just skipped, and waits for nothing. What cannot be seen is not well.
func (m *Manager) isWell(s *session, now time.Time) bool {
	var output core.HLSSession
	if m.deps.HLSLookup != nil {
		output, _ = m.deps.HLSLookup(s.id)
	}
	var skipped time.Time // by the encoder, which reads elsewhere from then on
	if output != nil {
		buffer, ok := output.(core.RecoveryBufferSource)
		if !ok {
			return false
		}
		skipped = buffer.RecoveryBuffer().SeekAt
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stoppedBySurface || s.awayReleased || !s.stopAt.IsZero() {
		return true
	}
	g := s.cur
	if g == nil || s.preparedOnly || s.switchFrom != "" || s.decisionPending.Load() || s.failingOver.Load() || s.directBitrateRestart.Load() {
		return false
	}
	if s.viewerState != "playing" && s.viewerState != "paused" || now.Sub(s.viewerAt) > viewerReportGap || s.viewing.watched < spareWatched {
		return false
	}
	// A player that reads from the service itself has bytes nobody here can see.
	if s.mediaBytes.Load() == 0 || s.redirect.pending() || s.redirect.delivered() {
		return false
	}
	if output == nil && s.decision != core.DecisionDirectPlay {
		return false
	}
	if now.Before(skipped.Add(m.opts.SpeedGrace)) || now.Before(s.directFillUntil) || s.exp.loading(now, s.exp.lastPos) {
		return false
	}
	last := g.stallTimes[len(g.stallTimes)-1]
	if !s.exp.bufferingSince.IsZero() || s.exp.stalled || now.Before(last.Add(spareAfter)) || now.Before(s.clientLinkStallAt.Add(spareAfter)) {
		return false
	}
	if g.deadRead.Load() != nil || g.deadReadAttempt.Load() != nil || g.backgroundFailover.Load() || g.retries() {
		return false
	}
	s.speedMu.Lock()
	defer s.speedMu.Unlock()
	if read := g.reads.oldest(now); read != nil {
		// A direct read that does not go on where the last one ended is a skip
		// that has nothing yet.
		if now.Sub(read.start) >= spareBlocked || output == nil && s.expectPos >= 0 && read.length > 0 && read.offset != s.expectPos {
			return false
		}
	}
	return !now.Before(s.graceUntil) && s.encoderSlowChecks == 0 &&
		s.slowChecks == 0 && s.slowBlockedSince.IsZero() && s.deliverySlowChecks.slowChecks == 0 && s.deliverySlowChecks.slowBlockedSince.IsZero()
}

// retries reports a direct read that failed and is about to be tried again.
func (g *generation) retries() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.retryPending
}

// couldWait reports that g plays from a source that is faster than the film.
func (s *session) couldWait(g *generation, now time.Time, delivery core.SourceDelivery, film float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != g || !s.readAheadHolderLocked() || s.viewerState != "playing" {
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
