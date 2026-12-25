package playback

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	playableReserve = 90 * time.Second
	// maxReserve is the most one reserve asks for.
	maxReserve = int64(256 << 20)
	// reservePlaceSlack is how far before the stored stretch the client's next
	// byte may seem to lie. It can be an estimate from the reported position.
	reservePlaceSlack = int64(8 << 20)
	// reserveSample is the least a reserve must fetch to judge its source.
	reserveSample = int64(32 << 20)
)

var (
	errReplacementNeedsEncoding = fmt.Errorf("replacement needs video encoding: %w", core.ErrNotAvailable)
)

func isNeedsEncodingRejection(err error) bool {
	return errors.Is(err, errReplacementNeedsEncoding)
}

// swapLatencyWindow keeps only a bounded recent history. The target is a
// source-cache hint, never a statement about decoded or delivered media.
type swapLatencyWindow struct {
	mu      sync.Mutex
	samples [32]time.Duration
	next    int
}

func (w *swapLatencyWindow) observe(d time.Duration) {
	if d <= 0 {
		return
	}
	w.mu.Lock()
	w.samples[w.next] = d
	w.next = (w.next + 1) % len(w.samples)
	w.mu.Unlock()
}

func (w *swapLatencyWindow) target() time.Duration {
	w.mu.Lock()
	var slowest time.Duration
	for _, d := range w.samples {
		slowest = max(slowest, d)
	}
	w.mu.Unlock()
	// Two observed handoff durations plus 20s of jitter, bounded to the
	// same two-minute lead allowed by the default encoder policy.
	return min(2*time.Minute, max(playableReserve, 2*slowest+20*time.Second))
}

type readAheadReport struct {
	source         core.ReadAheadLeadSetter
	playID         string
	position, lead int64
}

func (r *readAheadReport) driving() bool {
	return r.source != nil && r.source.DrivingReadAhead(r.playID, r.position, r.lead)
}

type reserveRequest struct {
	generation *generation
	revision   uint64
	position   time.Duration
	state      string
}

func (s *session) reserveRequestLocked(position time.Duration, state string) reserveRequest {
	return reserveRequest{s.cur, s.reserveRevision, position, state}
}

func (s *session) acceptsReserveLocked(q reserveRequest) bool {
	return !s.closed && s.cur == q.generation && s.reserveRevision == q.revision &&
		s.viewerState == q.state
}

type reserveState struct {
	mu            sync.Mutex
	from          time.Duration
	until         time.Duration
	generation    *generation
	running       bool
	early         bool // the running reserve only adds to a stretch that suffices
	cancel        context.CancelFunc
	ctx           context.Context
	start, next   int64 // the unbroken stretch of source bytes behind until
	planned       time.Duration
	report        *atomic.Pointer[readAheadReport]
	configVersion uint64
}

// inPlaceLocked reports whether the reserve belongs to this place of the
// film. Nothing is known to be stored before start: the client can come back
// there from a Range further on.
func (r *reserveState) inPlaceLocked(g *generation, position time.Duration, lo int64) bool {
	return r.generation == g && position >= r.from && lo+reservePlaceSlack >= r.start
}

// holdsLocked reports whether the client's next byte lo is stored, as far as
// the reserve knows. An empty stretch holds nothing.
func (r *reserveState) holdsLocked(g *generation, position time.Duration, lo int64) bool {
	return r.inPlaceLocked(g, position, lo) && r.start < r.next && lo < r.next
}

func (r *reserveState) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked(false)
}

func (r *reserveState) clearLocked(handover bool) {
	if handover && r.report != nil {
		// Let issued articles drain under the original deadline. Pause,
		// stop and a new reserve can still cancel them.
		r.report.Store(nil)
	} else {
		if r.cancel != nil {
			r.cancel()
		}
		r.cancel, r.report = nil, nil
	}
	r.ctx = nil
	r.start, r.next, r.planned = 0, 0, 0
	r.generation = nil
	r.running = false
	r.from, r.until = 0, 0
}

type standbyState struct {
	mu       sync.Mutex
	started  bool
	ready    *generation
	consumed chan struct{}
	prepared chan struct{}
}

// Source-cache reserve, independent of the player's own buffering policy. All
// reads use Engine.Prefetch's background priority and are capped at 256 MiB;
// the media-sized window is not held in RAM. No startup waits on this.
func (m *Manager) maintainReserve(s *session, q reserveRequest) {
	version := m.reserveConfigVersion.Load()
	if q.state != "playing" {
		if q.state == "paused" || q.state == "stopped" {
			m.clearReserveRequest(s, q, version, true, false)
		}
		return
	}
	if !m.sessionCountsForLimit(s, m.now()) {
		m.clearReserveRequest(s, q, version, true, false)
		return
	}
	config := m.config()
	cfg := config.Cache
	if m.deps.Cache == nil || cfg.Mode == "off" || cfg.PlaybackReadAhead() == 0 {
		m.clearReserveRequest(s, q, version, false, true)
		return
	}
	g, position := q.generation, q.position
	if g == nil || g.src == nil {
		return
	}
	maxBytes := maxReserve
	if g.res != nil && (g.res.Release.Protocol == core.ProtocolTorrent || g.res.Release.Protocol == core.ProtocolHTTP) {
		if config.Debrid.ReadAheadChunks < 0 {
			return
		}
		if config.Debrid.ReadAheadChunks > 0 {
			chunk := config.Debrid.ChunkBytes
			if chunk <= 0 {
				chunk = 8 << 20
			}
			if chunk < maxBytes {
				maxBytes = min(maxBytes, chunk*min(int64(config.Debrid.ReadAheadChunks), maxBytes/chunk))
			}
		}
	}
	info := g.infoSnapshot()
	var report *readAheadReport
	if info.Duration > 0 {
		report = m.publishReadAheadLead(s, q, version, info.Duration, cfg.PlaybackReadAhead())
	}
	r := &s.reserve
	if _, ok := g.src.(core.ReadAheadLeadSetter); ok {
		// Even a remux can switch to direct play in this generation.
		// An empty report keeps the worker eligible. Only handover stores nil.
		if report == nil {
			report = &readAheadReport{}
		}
		// Update the running worker even when speed or range prevents a refill.
		s.mu.Lock()
		if !s.acceptsReserveLocked(q) || version != m.reserveConfigVersion.Load() {
			s.mu.Unlock()
			return
		}
		r.mu.Lock()
		if r.generation == g && r.report != nil {
			r.report.Store(report)
		}
		r.mu.Unlock()
		s.mu.Unlock()
	}
	if info.Duration <= 0 {
		m.clearReserveRequest(s, q, version, false, false)
		return
	}
	if report != nil && report.driving() {
		s.mu.Lock()
		r.mu.Lock()
		if s.acceptsReserveLocked(q) && version == m.reserveConfigVersion.Load() &&
			r.generation == g && r.report != nil && r.report.Load() == report {
			r.clearLocked(true)
		}
		r.mu.Unlock()
		s.mu.Unlock()
		return
	}
	reserve := min(m.swapLatency.target(), cfg.PlaybackReadAhead())
	tm := g.timeMapSnapshot()
	source, playbackPrefetch := g.src.(interface {
		PrefetchPlaybackRange(context.Context, *core.WarmReadWindow, int64, int64) (start, next int64, err error)
	})
	deadline := 45 * time.Second
	media := replacementBps(g, 0)
	delivery, reportsDelivery := g.src.(core.SourceDeliveryReporter)
	adaptiveReserve := playbackPrefetch && reportsDelivery
	if adaptiveReserve {
		evidence, active := m.speedEvidence(s, g, m.now())
		if !active {
			return
		}
		reserve = cfg.PlaybackReadAhead()
		maxBytes = sourceReserveBytes(maxBytes, reserve, media, evidence.sourceRate())
	} else {
		s.speedMu.Lock()
		rate, known := s.speed.rate(m.now())
		s.speedMu.Unlock()
		if known && rate < mediaBps(info, g.src.Size())*1.25 {
			return
		}
	}
	lo := tm.WarmOffsetAt(position)
	if playbackPrefetch {
		lo = max(tm.OffsetAt(position), g.warmReads.Offset())
	}
	// A small configured reserve must still reach the current position.
	if current := tm.OffsetAt(position); current-lo >= maxBytes {
		lo = current
	}
	wantedUntil := min(info.Duration, position+reserve)
	hi := tm.OffsetAt(min(info.Duration, wantedUntil+4*time.Second))
	if adaptiveReserve {
		// Size ahead of the bytes the client is asking for, even when its
		// own buffer puts those requests ahead of the reported playhead.
		wantedUntil = min(info.Duration, max(position, tm.TimeAt(lo))+reserve)
		hi = tm.OffsetAt(wantedUntil)
	}
	n := min(max(0, hi-lo), maxBytes)
	until := min(wantedUntil, tm.TimeAt(lo+n))
	if n <= 0 || until <= position {
		return
	}
	var goal int64
	if adaptiveReserve && maxBytes == maxReserve {
		goal = m.watchedGoal(s, g, config, tm, info.Duration, position, lo)
		r.mu.Lock()
		grow := r.growsLocked(g, position, lo, goal)
		r.mu.Unlock()
		if !grow || !m.playsAlone(s) {
			goal = 0
		}
	}
	s.mu.Lock()
	if !s.acceptsReserveLocked(q) || s.preparedOnly || s.stoppedBySurface || s.awayReleased ||
		version != m.reserveConfigVersion.Load() {
		s.mu.Unlock()
		return
	}
	r.mu.Lock()
	refill, early := 30*time.Second, false
	covered := r.generation == g && position >= r.until-reserve && position < r.until &&
		(r.running || position+refill <= r.until)
	holds := r.holdsLocked(g, position, lo)
	if adaptiveReserve {
		refill = min(refill, (r.until-r.from)/2)
		early = r.growsLocked(g, position, lo, goal)
		switch {
		case r.running && r.early:
			// Only what was stored before it counts. A client that needs
			// more gets its own reserve now.
			covered = holds
		case r.running:
			covered = r.inPlaceLocked(g, position, lo) && position < r.planned
		default:
			// At a high bitrate the ordinary reserve is due at every report,
			// also while more than one is stored.
			covered = holds && !early && (position+refill <= r.until || r.next-lo >= n)
		}
	}
	if covered {
		r.mu.Unlock()
		s.mu.Unlock()
		return
	}
	var ctx context.Context
	var cancel context.CancelFunc
	parent := core.WithReadOrigin(g.ctx, "playback.reserve", "resume")
	if adaptiveReserve {
		ctx, cancel = context.WithCancel(parent)
		switch {
		case early:
			lo, n = r.next, maxReserve
			until = min(info.Duration, tm.TimeAt(lo+n))
		case holds && r.next < lo+n:
			n -= r.next - lo
			lo = r.next
		default:
			r.from, r.until, r.start, r.next = position, position, lo, lo
		}
	} else {
		ctx, cancel = context.WithTimeout(core.WithWarmReadWindow(parent, g.warmReads), deadline)
		r.from, r.until = position, until
	}
	if r.cancel != nil {
		r.cancel()
	}
	var current *atomic.Pointer[readAheadReport]
	if report != nil {
		current = new(atomic.Pointer[readAheadReport])
		current.Store(report)
		ctx = core.WithPlaybackReserve(ctx, func() bool {
			latest := current.Load()
			return latest == nil || latest.driving()
		})
	}
	r.report = current
	r.configVersion = version
	r.generation = g
	r.running, r.early = true, early
	r.ctx, r.cancel, r.planned = ctx, cancel, until
	r.mu.Unlock()
	s.mu.Unlock()
	if !g.acquire() {
		cancel()
		r.mu.Lock()
		if r.ctx == ctx {
			r.running = false
			if !adaptiveReserve {
				r.until = position
			}
		}
		r.mu.Unlock()
		return
	}
	m.mu.Lock()
	// An early reserve takes no slot from the ordinary ones.
	if m.closed || m.sessions[s.id] != s || !early && m.reserveActive >= 2 {
		m.mu.Unlock()
		cancel()
		g.release()
		r.mu.Lock()
		if r.ctx == ctx {
			r.running = false
			if !adaptiveReserve {
				r.until = position
			}
		}
		r.mu.Unlock()
		return
	}
	if !early {
		m.reserveActive++
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		if !early {
			defer func() { m.mu.Lock(); m.reserveActive--; m.mu.Unlock() }()
		}
		defer cancel()
		defer g.release()
		// These are source-byte hints, not proof that output has been decoded
		// or received. RecoveryBuffer reports contiguous published segments.
		m.log.Debug("source reserve planned", "session", s.id, "position", position, "offset", lo, "bytes", n, "indexPoints", len(tm.Points), "estimatedOffset", tm.OffsetAt(position))
		started := time.Now()
		var before int64
		var asked time.Time
		if adaptiveReserve {
			before, asked = delivery.SourceDelivery().Bytes, m.now()
		}
		var err error
		start, next := lo, lo
		if playbackPrefetch {
			start, next, err = source.PrefetchPlaybackRange(ctx, g.warmReads, lo, n)
			if adaptiveReserve && err != nil && ctx.Err() == nil && next < lo+n && core.SourceRetryAt(err).IsZero() {
				resumed := next
				var after int64
				after, next, err = source.PrefetchPlaybackRange(ctx, g.warmReads, resumed, lo+n-resumed)
				if after > resumed {
					start = after
				}
			}
		} else {
			err = m.deps.Engine.Prefetch(ctx, g.releaseID(), g.res.NZB, lo, n)
		}
		m.log.Debug("source reserve finished", "session", s.id, "release", g.releaseID(), "position", position,
			"bytes", n, "prefetch_ms", time.Since(started).Milliseconds(), "ok", err == nil)
		r.mu.Lock()
		if r.ctx == ctx {
			r.running = false
			if adaptiveReserve {
				if next > start { // stored something
					if start > lo { // past a gap
						r.start = start
					}
					r.next, r.until = next, min(until, tm.TimeAt(next))
				}
				// A client that reads beside the reserve counts in the delivery.
				fetched := min(delivery.SourceDelivery().Bytes-before, next-start)
				g.noteReserve(fetched, m.now().Sub(asked), err != nil, media)
			} else if err != nil {
				r.until = position
			}
		}
		r.mu.Unlock()
	}()
}

// watchedGoal is the source offset up to which direct play of a debrid file
// may store before its ordinary reserve is due, 0 for none: the time watched
// in this place, within the configured read-ahead and a tenth of the cache.
// next is the client's next byte.
func (m *Manager) watchedGoal(s *session, g *generation, config config.Config, tm TimeMap, duration, position time.Duration, next int64) int64 {
	cache, ok := m.deps.Cache.(interface{ PlaybackUsageLimit() int64 })
	if !ok || g.res == nil || g.res.Release.Protocol != core.ProtocolTorrent || config.Debrid.ReadAheadChunks != 0 {
		return 0
	}
	// A file with a single connection makes the client wait for a reserve.
	// Viewers on other nodes are not known here.
	if config.Debrid.MaxConnections == 1 || m.reg != nil || config.Cache.Storage == "shared" {
		return 0
	}
	s.mu.Lock()
	watched := s.watchedInPlaceLocked()
	direct := s.decision == core.DecisionDirectPlay && !s.redirect.delivered()
	s.mu.Unlock()
	// The newest Range can belong to a seek not reported yet, or to a second
	// connection.
	if !direct || next-tm.OffsetAt(position) > maxReserve {
		return 0
	}
	target := min(watched, config.Cache.PlaybackReadAhead())
	_, goal := directPlayGoal(tm, duration, max(position, tm.TimeAt(next)), target)
	if limit := cache.PlaybackUsageLimit(); limit >= 0 {
		goal = min(goal, next+limit/10)
	}
	return goal
}

// growsLocked reports whether the stored stretch holds the client's next byte
// lo, ends a whole reserve or more before goal, and has a source that keeps up.
func (r *reserveState) growsLocked(g *generation, position time.Duration, lo, goal int64) bool {
	return !r.running && r.holdsLocked(g, position, lo) && goal-r.next >= maxReserve && g.reserveKeepsUp.Load()
}

// playsAlone reports whether no other session holds a stream-limit slot and
// no play or live channel is starting or running.
func (m *Manager) playsAlone(s *session) bool {
	m.mu.Lock()
	pending := len(m.pendingSessionsLocked())
	sessions := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	now := m.now()
	return pending == 0 && !slices.ContainsFunc(sessions, func(o *session) bool {
		return o != s && m.sessionCountsForLimit(o, now)
	})
}

// noteReserve judges the source by the bytes a reserve fetched over the
// network and the time it took. A few bytes say nothing.
func (g *generation) noteReserve(fetched int64, took time.Duration, failed bool, media float64) {
	if failed {
		g.reserveKeepsUp.Store(false)
	} else if fetched >= reserveSample {
		g.reserveKeepsUp.Store(media > 0 && float64(fetched) >= 1.25*media*took.Seconds())
	}
}

// publishReadAheadLead hands direct play's read-ahead to a source whose own
// read-ahead takes a lead (the Usenet engine): max(floor, read-ahead) of
// media, turned into bytes with the time map around the playhead; the source
// fills it in the background within its share of the room its cache can
// admit. The source can take the lead before it has a reader, for example
// on a cached opening. Nothing here reads or waits on the cache. While a
// session on the backend, this one included, is not direct play, the lead
// is withdrawn and the reserve applies as before.
func (m *Manager) publishReadAheadLead(s *session, q reserveRequest, version uint64, duration, readAhead time.Duration) *readAheadReport {
	g := q.generation
	setter, ok := g.src.(core.ReadAheadLeadSetter)
	if !ok {
		return nil
	}
	from, end := directPlayGoal(g.timeMapSnapshot(), duration, q.position, max(m.swapLatency.target(), readAhead))
	m.readAheadLeadMu.Lock()
	defer m.readAheadLeadMu.Unlock()
	_, encoder := m.backendUse(s, g.src)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.acceptsReserveLocked(q) || s.preparedOnly || s.stoppedBySurface || s.awayReleased ||
		s.decision != core.DecisionDirectPlay || version != m.reserveConfigVersion.Load() {
		return nil
	}
	if encoder {
		// Keep the reserve ready to yield if the encoder leaves.
		setter.SetReadAheadLead(0, 0)
	} else if !setter.SetReadAheadLead(from, end-from) || end <= from {
		return nil
	}
	return &readAheadReport{source: setter, playID: s.id, position: from, lead: end - from}
}

// clearReserveRequest applies only to the report that decided to withdraw.
// Take the shared lead lock before checking sibling sessions and withdrawing.
func (m *Manager) clearReserveRequest(s *session, q reserveRequest, version uint64, stop, force bool) {
	m.readAheadLeadMu.Lock()
	defer m.readAheadLeadMu.Unlock()
	var src core.MediaSource
	if q.generation != nil {
		src = q.generation.src
	}
	var playing bool
	if _, ok := src.(core.ReadAheadLeadSetter); ok && !force {
		playing, _ = m.backendUse(s, src)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Pause and stop still cancel this report's reserve across config
	// changes. Only playing reports make config-dependent decisions here.
	if !s.acceptsReserveLocked(q) || (q.state == "playing" && version != m.reserveConfigVersion.Load()) {
		return
	}
	if stop {
		s.reserve.stop()
	}
	if !playing {
		withdrawReadAheadLead(src)
	}
}

// releaseReadAheadLead withdraws the lead of a session that stopped playing,
// unless another viewer of the backend still plays.
func (m *Manager) releaseReadAheadLead(s *session) {
	m.readAheadLeadMu.Lock()
	defer m.readAheadLeadMu.Unlock()
	if g := s.current(); g != nil {
		if _, ok := g.src.(core.ReadAheadLeadSetter); ok {
			if playing, _ := m.backendUse(s, g.src); !playing {
				s.mu.Lock()
				if s.cur == g && (s.closed || s.viewerState == "paused" || s.viewerState == "stopped") {
					withdrawReadAheadLead(g.src)
				}
				s.mu.Unlock()
			}
		}
	}
}

// backendUse reports, from the sessions in memory reading src, whether one
// other than s is playing, and whether one (s included) is not direct play.
func (m *Manager) backendUse(s *session, src core.MediaSource) (othersPlaying, encoder bool) {
	m.mu.Lock()
	sessions := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	for _, o := range sessions {
		o.mu.Lock()
		if o.cur != nil && o.cur.src == src && o.readAheadHolderLocked() {
			encoder = encoder || o.decision != "" && o.decision != core.DecisionDirectPlay
			othersPlaying = othersPlaying || o != s && o.viewerState == "playing"
		}
		o.mu.Unlock()
	}
	return othersPlaying, encoder
}

func (s *session) readAheadHolderLocked() bool {
	return !s.closed && !s.preparedOnly && !s.stoppedBySurface && !s.awayReleased && s.stopAt.IsZero()
}

// directPlayGoal is a direct-play lead of target as source bytes: from the
// playhead's offset to the offset of position+target on the time map, so
// variable bitrate is followed; a lead past the end of the media takes the
// rest of the file. It has no clock.
func directPlayGoal(tm TimeMap, duration, position, target time.Duration) (from, end int64) {
	position = max(0, position)
	from = tm.OffsetAt(position)
	if target >= duration-position {
		return from, tm.Size
	}
	return from, max(from, tm.OffsetAt(position+target))
}

func (m *Manager) withdrawSessionReadAheadLead(s *session, g *generation) {
	if g == nil {
		return
	}
	setter, ok := g.src.(core.ReadAheadLeadSetter)
	if !ok {
		return
	}
	m.readAheadLeadMu.Lock()
	defer m.readAheadLeadMu.Unlock()
	playing, _ := m.backendUse(s, g.src)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cur != g {
		return
	}
	// An active encoder still vetoes shared read-ahead. A parked or stopped
	// holder can only withdraw when there is no live sibling to take over.
	if s.readAheadHolderLocked() {
		if s.decision == "" || s.decision == core.DecisionDirectPlay {
			return
		}
	} else if playing {
		return
	}
	setter.SetReadAheadLead(0, 0)
}

func (m *Manager) withdrawSharedReadAheadLead(src core.MediaSource) {
	m.readAheadLeadMu.Lock()
	defer m.readAheadLeadMu.Unlock()
	withdrawReadAheadLead(src)
}

func withdrawReadAheadLead(src core.MediaSource) {
	if setter, ok := src.(core.ReadAheadLeadSetter); ok {
		setter.SetReadAheadLead(0, 0)
	}
}

// A source keeping up can fill the configured window. On a slower source,
// bound the work to the bytes it can deliver over that same span.
func sourceReserveBytes(limit int64, target time.Duration, media, rate float64) int64 {
	bps := media
	if rate > 0 && (bps <= 0 || rate < bps) {
		bps = rate
	}
	if bps <= 0 {
		return limit
	}
	return int64(min(float64(limit), max(1, bps*target.Seconds())))
}

// Prepare one replacement while the current encoder and delivered buffer keep
// playing. Retain the opened/probed generation, not just its NZB. Ownership
// transfers once to failover; otherwise the parent/session cancellation closes
// it and revokes its loopback grant. Speculation never changes watch state.
func (m *Manager) prepareSpeedAlternate(g *generation) {
	if m.config().Cache.DisableSpeculation || g.sess.isKind() {
		return
	}
	if m.deps.HLSLookup != nil {
		if hls, ok := m.deps.HLSLookup(g.sess.id); ok && hls != nil && !canSwapToVideoCopy(hls) {
			return
		}
	}
	d := &g.standby
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return
	}
	d.started = true
	d.consumed = make(chan struct{})
	d.prepared = make(chan struct{})
	d.mu.Unlock()
	m.mu.Lock()
	if m.closed || m.standbyActive >= 2 {
		m.mu.Unlock()
		d.mu.Lock()
		d.started = false
		close(d.prepared)
		d.mu.Unlock()
		return
	}
	m.standbyActive++
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		var signal sync.Once
		readySignal := d.prepared
		notify := func() { signal.Do(func() { close(readySignal) }) }
		defer notify()
		defer func() { m.mu.Lock(); m.standbyActive--; m.mu.Unlock() }()
		s := g.sess
		ctx, cancel := context.WithTimeout(g.ctx, 20*time.Second)
		stop := context.AfterFunc(s.stopCtx, cancel)
		defer stop()
		defer cancel()
		s.mu.Lock()
		tried := append(slices.Clone(s.tried), g.releaseID())
		alts := slices.Clone(s.alternates)
		s.mu.Unlock()
		alts = orderLowerBitrateFirst(alts, g.res.Release)
		started := time.Now()
		currentBps := mediaBps(g.infoSnapshot(), g.src.Size())
		// Keep the resolver's quality order among candidates that can help.
		alts = slices.DeleteFunc(alts, func(r core.Release) bool {
			return r.Size > 0 && g.infoSnapshot().Duration > 0 && float64(r.Size)/g.infoSnapshot().Duration.Seconds() >= currentBps
		})

		ctx = context.WithValue(ctx, slowSourceSearchKey{}, g.res.Release)
		res, err := m.nextResolutionWithBudget(ctx, s, &tried, nil, alts, searchKnownAlternates, &failoverBudget{remaining: 1})
		if err != nil {
			return
		}
		fallback := func(size int64) core.MediaInfo { return core.MediaInfo{Size: size, Estimated: true} }
		prepared, err := m.openGeneration(ctx, s, res, fallback)
		if err != nil {
			return
		}
		keep := false
		defer func() {
			if !keep {
				m.dropGeneration(prepared)
			}
		}()
		if err := m.preflightSwap(ctx, s, prepared); err != nil {
			return
		}
		copyable := true
		if hls, ok := m.deps.HLSLookup(s.id); ok {
			if p, ok := hls.(interface{ SwapWouldCopyVideo(core.MediaInfo) bool }); ok {
				copyable = p.SwapWouldCopyVideo(prepared.infoSnapshot())
			}
		}
		// A standby that needs encoding can still be used after the live
		// search checks for a compatible copy. Skip speculative read-ahead.
		if copyable {
			bps := replacementBps(prepared, g.infoSnapshot().Duration)
			if bps <= 0 || bps >= currentBps {
				return
			}
			if err := m.warmAlternateWindow(ctx, g, prepared); err != nil {
				m.rememberOpenFailure(s, prepared.res.Release, err)
				return
			}
		}
		if ctx.Err() != nil || s.current() != g {
			return
		}
		keep = true
		d.mu.Lock()
		d.ready = prepared
		d.mu.Unlock()
		notify()
		m.log.Info("playback alternate prepared", "session", s.id, "release", prepared.releaseID(), "took", time.Since(started))
		select {
		case <-d.consumed:
			return
		case <-g.ctx.Done():
		case <-s.stopCtx.Done():
		}
		d.mu.Lock()
		abandoned := d.ready
		d.ready = nil
		d.mu.Unlock()
		if abandoned != nil {
			m.dropGeneration(abandoned)
		}
	}()
}

func (g *generation) takeSpeedAlternate(tried []string) *generation {
	d := &g.standby
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ready == nil || slices.Contains(tried, d.ready.releaseID()) {
		return nil
	}
	next := d.ready
	d.ready = nil
	close(d.consumed)
	return next
}

// Buffer runway under a sustained deficit. Unknown buffer evidence leaves the
// legacy hysteresis intact; zero known runway calls for immediate recovery.
func bufferRunway(buffer time.Duration, ratio float64) time.Duration {
	if ratio >= 1 {
		return time.Hour
	}
	if ratio < 0 {
		ratio = 0
	}
	return time.Duration(float64(max(0, buffer)) / (1 - ratio))
}

// Track only time actually blocked inside live source reads. Encoder pauses,
// HTTP backpressure, probes and speculative reads are not network outages.
type sourceRead struct {
	start          time.Time
	offset, length int64
	interrupt      context.CancelCauseFunc
}

type pendingSourceReads struct {
	mu    sync.Mutex
	waits map[*sourceRead]struct{}
}

func (p *pendingSourceReads) begin(now time.Time) func() {
	return p.beginRange(now, 0, 0, nil)
}

func (p *pendingSourceReads) beginRange(now time.Time, offset, length int64, interrupt context.CancelCauseFunc) func() {
	read := &sourceRead{start: now, offset: offset, length: length, interrupt: interrupt}
	p.mu.Lock()
	if p.waits == nil {
		p.waits = make(map[*sourceRead]struct{})
	}
	p.waits[read] = struct{}{}
	p.mu.Unlock()
	return func() { p.mu.Lock(); delete(p.waits, read); p.mu.Unlock() }
}

func (p *pendingSourceReads) oldest(now time.Time) *sourceRead {
	p.mu.Lock()
	defer p.mu.Unlock()
	var oldest *sourceRead
	for read := range p.waits {
		if read.start.Before(now) && (oldest == nil || read.start.Before(oldest.start)) {
			oldest = read
		}
	}
	return oldest
}

func (p *pendingSourceReads) contains(read *sourceRead) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, found := p.waits[read]
	return found
}

func (m *Manager) warmAlternateWindow(ctx context.Context, current, next *generation) error {
	position, _, _ := m.repairHorizon(current, core.RepairEvent{Offset: -1})
	if hls, ok := m.deps.HLSLookup(current.sess.id); ok {
		if source, ok := hls.(core.RecoveryBufferSource); ok {
			b := source.RecoveryBuffer()
			if b.ReadyUntil > position && b.ReadyUntil < next.infoSnapshot().Duration {
				position = b.ReadyUntil
			}
		}
	}
	position = m.alignForFailover(ctx, current.sess, current, next, position)
	tm := next.timeMapSnapshot()
	lo := tm.KeyframeOffsetAt(max(0, position-4*time.Second))
	if len(tm.Points) == 0 {
		lo = tm.OffsetAt(max(0, position-8*time.Second))
	}
	if err := m.deps.Engine.Prefetch(ctx, next.releaseID(), next.res.NZB, 0, min(int64(2<<20), tm.Size)); err != nil {
		return err
	}
	return m.deps.Engine.Prefetch(ctx, next.releaseID(), next.res.NZB, lo, min(int64(4<<20), max(0, tm.Size-lo)))
}

// Spend at most a small fraction of proven runway joining work already in
// progress. Do not race a duplicate grab/probe while the standby warms bytes.
func (m *Manager) joinSpeedAlternate(ctx context.Context, g *generation, tried []string) *generation {
	if ready := g.takeSpeedAlternate(tried); ready != nil {
		return ready
	}
	_, buffer, known := m.repairHorizon(g, core.RepairEvent{Offset: -1})
	if !known || buffer < 4*time.Second {
		return nil
	}
	return waitSpeedAlternate(ctx, g, tried, min(2*time.Second, buffer/4))
}

func waitSpeedAlternate(ctx context.Context, g *generation, tried []string, wait time.Duration) *generation {
	if ready := g.takeSpeedAlternate(tried); ready != nil {
		return ready
	}
	g.standby.mu.Lock()
	done := g.standby.prepared
	g.standby.mu.Unlock()
	if done == nil {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return g.takeSpeedAlternate(tried)
	case <-ctx.Done():
		return nil
	case <-timer.C:
		return nil
	}
}
