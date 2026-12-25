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
	if !ok || m.PreviewPlaybackBusy() {
		return false
	}
	now := m.now()
	m.mu.Lock()
	sessions := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	return !slices.ContainsFunc(sessions, func(s *session) bool { return s.needsItsSource(now, m.opts.SpeedGrace) }) &&
		g.sess.playsSmoothly(g, now) && m.sourceOutrunsFilm(g, now) && src.SpareReady()
}

// needsItsSource reports a play that starts, has just skipped, waits, or did
// so lately.
func (s *session) needsItsSource(now time.Time, grace time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.cur
	if g == nil || !s.readAheadHolderLocked() || s.viewerState == "paused" || s.viewerState == "stopped" {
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
	return now.Before(s.genSince.Add(grace)) || now.Before(s.speedSeekAt.Add(grace)) ||
		s.slowChecks > 0 || !s.slowBlockedSince.IsZero() || s.deliverySlowChecks.slowChecks > 0
}

// playsSmoothly reports a viewer who watches g through Ether. One whose player
// reads from the service itself has bytes that nobody here can see.
func (s *session) playsSmoothly(g *generation, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur == g && s.readAheadHolderLocked() && s.viewerState == "playing" && now.Sub(s.viewerAt) <= viewerReportGap &&
		s.viewing.watched >= spareWatched && !s.redirect.delivered() && !s.redirect.pending()
}

// sourceOutrunsFilm looks at the last seconds of delivery: what came in the
// time in which something was asked for. A play whose film is all here for now
// asks for nothing, which is as good as a fast source.
func (m *Manager) sourceOutrunsFilm(g *generation, now time.Time) bool {
	film := mediaBps(g.infoSnapshot(), g.src.Size())
	evidence, valid := m.speedEvidence(g.sess, g, now)
	if !valid || film <= 0 || !evidence.hasDelivery {
		return false
	}
	g.sess.speedMu.Lock()
	defer g.sess.speedMu.Unlock()
	base := g.sess.delivery.samples[0]
	if now.Sub(base.at) < spareSpeedSpan {
		return false
	}
	bytes, busy := evidence.delivery.Bytes-base.bytes, evidence.delivery.Busy-base.busy
	return float64(bytes) >= spareSpeed*film*busy.Seconds()
}
