package playback

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Previews of parts that nobody has watched ask the film's service beside the
// play. They wait until every play from this service is well and this one has
// shown that its source is faster than the film.

const (
	spareWatched   = 30 * time.Second // of smooth playing before the first read
	spareAfter     = 2 * time.Minute  // after a stall
	spareBlocked   = 2 * time.Second  // a read of a play that waits longer is in trouble
	spareSpeed     = 1.25             // times the film's own rate
	spareSpeedSpan = 6 * time.Second  // of delivery that says how fast the source is
	spareGap       = 5 * time.Second  // from one request to the next: 12 a minute for the whole server
	spareWatch     = 100 * time.Millisecond
)

// sparePace spaces the requests of all titles.
type sparePace struct {
	mu   sync.Mutex
	last time.Time
	gap  time.Duration
}

func (p *sparePace) wait(ctx context.Context) error {
	p.mu.Lock()
	timer := time.NewTimer(time.Until(p.last.Add(p.gap)))
	p.mu.Unlock()
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *sparePace) began() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = time.Now()
}

// SpareReadReady reports that nothing on this server would miss one request to
// the service of the title behind input, and whether that can ever be. Ask again
// before each.
func (m *Manager) SpareReadReady(input string) (now, ever bool) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return false, false
	}
	defer g.release()
	src, ok := g.src.(core.SpareReader)
	if _, reports := g.src.(core.SourceDeliveryReporter); !ok || !reports {
		return false, false
	}
	now, ever = src.SpareReady()
	return now && m.playsAreWell(g), ever
}

// SparePreviewInput offers the indexed keyframe at or before at (title time) as
// HeldPreviewInput does, and asks the title's service for what is not here:
// once for the frame, once more when that was too short, and for the title's
// setup if nobody has read it yet. Each request keeps the pace and is sent only
// while SpareReadReady. asked reports that one was sent. The error is
// context.Canceled when the reads gave way to something else.
func (m *Manager) SparePreviewInput(ctx context.Context, input string, at time.Duration) (url string, release func(), asked bool, err error) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return "", nil, false, core.ErrNotAvailable
	}
	defer g.release()
	reading, cancel := context.WithCancel(ctx)
	defer cancel()
	if g.ctx != nil {
		defer context.AfterFunc(g.ctx, cancel)()
	}
	read := func(ctx context.Context, g *generation, off, length int64) ([]byte, error) {
		if held, ok := g.src.(core.HeldReaderAt); ok && held.HeldFrom(off, length) >= length {
			if data, err := readHeldSpan(ctx, g, off, length); err == nil {
				return data, nil
			}
		}
		data, sent, err := m.readSpareSpan(ctx, input, g, off, length)
		asked = asked || sent
		return data, err
	}
	index := g.previewIndex()
	if index.source == core.KeyframeIndexMP4STSS {
		off, length, ok := index.heldSpan(at)
		if !ok {
			return "", nil, false, core.ErrNotAvailable
		}
		sample, err := read(reading, g, off, length)
		if err != nil {
			return "", nil, asked, err
		}
		url, _, release, err = m.scopedBackgroundInput(ctx, input, sample, off, previewReadBudget, false, false, false)
		return url, release, asked, err
	}
	point, end, ok := index.at(at)
	if !ok || index.source != core.KeyframeIndexMKVCues && index.source != core.KeyframeIndexMP4SIDX || g.preview.isOdd() {
		return "", nil, false, core.ErrNotAvailable
	}
	clip, err := m.readPreviewClip(reading, g, index, point, end, false, read)
	if err != nil {
		return "", nil, asked, err
	}
	url, release, err = m.newPreviewInput(ctx, input, clip)
	return url, release, asked, err
}

// readSpareSpan is one request to the title's service.
func (m *Manager) readSpareSpan(ctx context.Context, input string, g *generation, off, length int64) (data []byte, sent bool, err error) {
	src, ok := g.src.(core.SpareReader)
	if !ok {
		return nil, false, core.ErrNotAvailable
	}
	if err := m.sparePace.wait(ctx); err != nil {
		return nil, false, err
	}
	if now, _ := m.SpareReadReady(input); !now {
		return nil, false, context.Canceled
	}
	ctx, cancel := context.WithCancel(ctx)
	watched := make(chan struct{})
	defer func() { cancel(); <-watched }() // it looks at the source, which is let go after this
	go func() {
		defer close(watched)
		tick := time.NewTicker(spareWatch)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !m.playsAreWell(g) {
					cancel()
					return
				}
			}
		}
	}()
	g.backgroundRequests.Add(1)
	defer g.backgroundRequests.Add(-1)
	m.sparePace.began()
	data = make([]byte, length)
	began := time.Now()
	err = src.ReadSpareContext(ctx, data, off)
	m.log.Debug("spare read", "release", g.releaseID(), "offset", off, "bytes", length, "elapsed", time.Since(began), "err", err)
	switch {
	case errors.Is(err, core.ErrNotAvailable):
		return nil, false, context.Canceled // something else was quicker
	case err != nil:
		return nil, true, err
	}
	g.backgroundReadBytes.Add(length)
	return data, true, nil
}

// playsAreWell reports that every play from the service of g is well, and that
// the one of g could do without its source for a moment.
func (m *Manager) playsAreWell(g *generation) bool {
	src, ok := g.src.(core.SpareReader)
	delivery, film, measured := g.sourceSpeed()
	if !ok || !measured {
		return false
	}
	service, now := src.SpareService(), m.now()
	m.mu.Lock()
	// What a play that is being opened will read from is not known yet.
	opening := m.pendingN > 0 || m.pendingVersionSwitches > 0 || m.standbyActive > 0
	sessions := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	return !opening && !slices.ContainsFunc(sessions, func(s *session) bool { return !m.isWell(s, service, now) }) &&
		g.sess.couldWait(g, now, delivery, film)
}

// sourceSpeed is what the source has brought so far and the film's own rate.
func (g *generation) sourceSpeed() (delivery core.SourceDelivery, film float64, measured bool) {
	reports, ok := g.src.(core.SourceDeliveryReporter)
	if film = mediaBps(g.infoSnapshot(), g.src.Size()); !ok || film <= 0 {
		return delivery, film, false
	}
	return reports.SourceDelivery(), film, true
}

// isWell reports that a play has ended or not begun, reads from another
// service, or runs: it got its film from here for a while, has not just skipped,
// and waits for nothing. A player that says nothing is judged by its reads.
func (m *Manager) isWell(s *session, service string, now time.Time) bool {
	var output core.HLSSession
	if m.deps.HLSLookup != nil {
		output, _ = m.deps.HLSLookup(s.id)
	}
	var skipped time.Time // by the encoder, which reads elsewhere from then on
	switch output := output.(type) {
	case core.RecoveryBufferSource:
		skipped = output.RecoveryBuffer().SeekAt
	case core.SeekTracker:
		skipped = output.SeekAt()
	}
	g := s.current()
	var delivery core.SourceDelivery
	var film float64
	var elsewhere bool
	if g != nil {
		src, ok := g.src.(core.SpareReader)
		elsewhere = !ok || src.SpareService() != service
		delivery, film, _ = g.sourceSpeed()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stoppedBySurface || s.awayReleased || !s.stopAt.IsZero() {
		return true
	}
	if g == nil || s.cur != g {
		return false
	}
	if elsewhere || s.onlyPrepared() {
		return true
	}
	if s.preparedOnly || s.switchFrom != "" || s.decisionPending.Load() || s.failingOver.Load() || s.directBitrateRestart.Load() ||
		s.requiresRemux || s.inputFailureReason != "" {
		return false
	}
	silent := s.silent(now)
	if silent && now.Sub(s.startedAt) < spareWatched ||
		!silent && (s.viewerState != "playing" && s.viewerState != "paused" || s.viewing.watched < spareWatched) {
		return false
	}
	// A player that reads from the service itself has bytes nobody here can see.
	if s.mediaBytes.Load() == 0 || s.redirect.delivered() {
		return false
	}
	if output == nil && s.decision != core.DecisionDirectPlay && s.viewerState != "paused" {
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
	if silent && delivery.Busy > 0 && !s.sourceIsFast(now, delivery, film) {
		return false
	}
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

// silent reports a play whose player has not said lately how it fares. The
// caller holds s.mu.
func (s *session) silent(now time.Time) bool {
	return now.Sub(s.viewerAt) > viewerReportGap && now.Sub(s.lastProgressAt) > viewerReportGap
}

// onlyPrepared reports a title that nobody has asked anything of and that
// reads nothing now. Its first request ends a spare read. The caller holds s.mu,
// and s.cur is there.
func (s *session) onlyPrepared() bool {
	g := s.cur
	if !s.preparedOnly || s.switchFrom != "" || s.decisionPending.Load() || s.viewerState != "" ||
		s.firstMediaRequestSeen || s.mediaBytes.Load() != 0 || s.activeReads.Load() != 0 {
		return false
	}
	select {
	case <-g.indexReady:
	default:
		return false
	}
	reports, ok := g.src.(core.SourceDeliveryReporter)
	return !(ok && reports.SourceDelivery().InFlight > 0) && g.reads.none() && g.backgroundRequests.Load() == 0 && !s.warm.reading()
}

// retries reports a direct read that failed and is about to be tried again.
func (g *generation) retries() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.retryPending
}

// couldWait reports that somebody watches g, and that its source is faster than
// the film. A player that has told how it fares and no longer does is gone; one
// that never tells anything has to ask for its film.
func (s *session) couldWait(g *generation, now time.Time, delivery core.SourceDelivery, film float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != g || !s.readAheadHolderLocked() {
		return false
	}
	if s.viewerState != "" || !s.viewerAt.IsZero() {
		if s.viewerState != "playing" || s.silent(now) {
			return false
		}
	} else if s.activeReads.Load() == 0 && now.Sub(s.lastMediaAt) > viewerReportGap {
		return false
	}
	s.speedMu.Lock()
	defer s.speedMu.Unlock()
	return s.sourceIsFast(now, delivery, film)
}

// sourceIsFast reports that the source brought the film faster than it plays.
// It only looks at the samples that are there. The caller holds s.speedMu.
func (s *session) sourceIsFast(now time.Time, delivery core.SourceDelivery, film float64) bool {
	var base deliverySample // the oldest in the window; without one the whole time counts
	known := false
	for _, sample := range s.delivery.samples[:s.delivery.count] {
		if delivery.Bytes < sample.bytes || delivery.Fetches < sample.fetches || delivery.Busy != 0 && delivery.Busy < sample.busy {
			continue // of another source
		}
		known = true
		if now.Sub(sample.at) <= speedWindow*time.Second {
			base = sample
			break
		}
	}
	if !known || now.Sub(base.at) < spareSpeedSpan {
		return false
	}
	// What came in the time in which something was asked for. A play that has
	// all it needs for now asks for nothing: then the whole time counts. One
	// that waits without asking has a read that waits.
	bytes, busy := delivery.Bytes-base.bytes, delivery.Busy-base.busy
	if busy <= 0 {
		bytes, busy = delivery.Bytes, delivery.Busy
	}
	return bytes > 0 && float64(bytes) >= spareSpeed*film*busy.Seconds()
}
