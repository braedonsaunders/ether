package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

const playableReserve = 90 * time.Second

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

type reserveState struct {
	mu         sync.Mutex
	from       time.Duration
	until      time.Duration
	generation *generation
	running    bool
	direct     bool // the held reserve follows the direct-play time policy
	// confirmed: the finished direct-play window was checked on disk
	// (durable prefetch) or by the source itself (playback-range prefetch).
	confirmed bool
	// hold: after a direct-play run that was not kept on disk, or a plan
	// that left nothing, no new run starts while the playhead stays in
	// [from, hold).
	hold time.Duration
	// capped: the last confirming run was not kept on disk, so the next
	// one plans no more than the size used before time-based sizing.
	capped     bool
	capVersion uint64      // config version the cap was set under
	capGen     *generation // source the cap was set on
	// run identifies the dispatched run; a completion applies only while
	// it is still the current one.
	run      uint64
	planning bool // a direct-play report is planning; see maintainReserve
	// mark, markFrom: after a direct-play run that kept nothing, the end
	// of its first slice (the request the previous sizing would have
	// made) and where the previous gate would have started waiting for
	// it. Gate only; never advertised.
	mark, markFrom time.Duration
	// keepFrom, keepUntil: a running direct-play request is kept for
	// reports in [keepFrom, keepUntil): from where the previous code's window
	// for its first slice began to the later of the run's planned end and
	// that window's end.
	keepFrom, keepUntil time.Duration
	cancel              context.CancelFunc
}

func (r *reserveState) stop() {
	r.mu.Lock()
	r.stopLocked()
	r.mu.Unlock()
}

func (r *reserveState) stopLocked() {
	if r.cancel != nil {
		r.cancel()
	}
	r.run++
	r.cancel = nil
	r.generation = nil
	r.running = false
	r.direct = false
	r.from, r.until, r.hold = 0, 0, 0
	r.mark, r.markFrom = 0, 0
}

type standbyState struct {
	mu       sync.Mutex
	started  bool
	ready    *generation
	consumed chan struct{}
	prepared chan struct{}
}

// Source-cache reserve, independent of the player's own buffering policy. All
// reads use background priority and land in the cache; the media-sized window
// is not held in RAM. No startup waits on this. planReserve sizes each run.
func (m *Manager) maintainReserve(s *session, position time.Duration, state string) {
	if state != "playing" {
		if state == "paused" || state == "stopped" {
			s.reserve.stop()
		}
		return
	}
	// What this plan acts on is captured before its first call that can
	// block (the policy lookup included); lockIfCurrent compares all of it
	// with the present before the plan changes anything.
	r := &s.reserve
	s.mu.Lock()
	playing, g := s.viewerState == "playing", s.cur
	r.mu.Lock()
	facts := reserveFacts{run: r.run, g: g, version: m.reserveConfigVersion.Load()}
	r.mu.Unlock()
	s.mu.Unlock()
	if !playing {
		return
	}
	facts.direct = m.reserveDirectPlay(s)
	if !m.sessionCountsForLimit(s, m.now()) {
		// The liveness lookup can block: stop only the reserve this
		// report saw, never a run started meanwhile.
		r.mu.Lock()
		if r.run == facts.run {
			r.stopLocked()
		}
		r.mu.Unlock()
		return
	}
	version := facts.version
	config := m.config()
	cfg := config.Cache
	if m.deps.Cache == nil || cfg.Mode == "off" || cfg.PlaybackReadAhead() == 0 {
		return
	}
	if g == nil || g.src == nil {
		return
	}
	in := reserveInput{position: position, floor: m.swapLatency.target(), readAhead: cfg.PlaybackReadAhead()}
	if g.res != nil && (g.res.Release.Protocol == core.ProtocolTorrent || g.res.Release.Protocol == core.ProtocolHTTP) {
		if config.Debrid.ReadAheadChunks < 0 {
			return
		}
		in.chunks, in.chunkBytes = config.Debrid.ReadAheadChunks, config.Debrid.ChunkBytes
	}
	info := g.infoSnapshot()
	if info.Duration <= 0 {
		return
	}
	in.duration = info.Duration
	in.tm = g.timeMapSnapshot()
	tm := in.tm
	source, playbackPrefetch := g.src.(interface {
		PrefetchPlaybackRange(context.Context, int64, int64) error
	})
	in.exact = playbackPrefetch
	deadline := 45 * time.Second
	media := replacementBps(g, 0)
	_, reportsDelivery := g.src.(core.SourceDeliveryReporter)
	adaptiveReserve := playbackPrefetch && reportsDelivery
	if adaptiveReserve {
		evidence, active := m.speedEvidence(s, g, m.now())
		if !active {
			return
		}
		rate := evidence.sourceRate()
		_, deadline = sourceReserveBudget(0, media, rate)
		in.budget = func(limit int64) int64 {
			n, _ := sourceReserveBudget(limit, media, rate)
			return n
		}
	} else {
		s.speedMu.Lock()
		rate, known := s.speed.rate(m.now())
		s.speedMu.Unlock()
		if known && rate < mediaBps(info, g.src.Size())*1.25 {
			return
		}
	}
	in.direct = facts.direct
	if in.direct {
		// Direct play plans a negative report from the start; encoder
		// sessions keep the previous rule exactly, raw position included.
		position = max(0, position)
		in.position = position
	}
	target := reserveTarget(in)
	var durable core.DurablePrefetcher
	if in.direct && !playbackPrefetch && g.res != nil && reserveConfirmable(g.res.Release, g.res.NZB) {
		durable, _ = m.deps.Engine.(core.DurablePrefetcher)
	}
	// The cheap gates come first: the cache limit is read only when a run
	// is about to start, not on every progress report.
	r.mu.Lock()
	wait := r.waits(g, position, target, adaptiveReserve, in.direct)
	r.mu.Unlock()
	if wait || !m.lockIfCurrent(s, facts) {
		return
	}
	if r.waits(g, position, target, adaptiveReserve, in.direct) {
		r.mu.Unlock()
		return
	}
	if in.direct {
		// One direct-play report at a time plans for a session: the flag
		// is taken under r.mu, so a concurrent report returns here and
		// only one reads the cache limit and dispatches.
		if r.planning {
			r.mu.Unlock()
			return
		}
		r.planning = true
		defer func() {
			r.mu.Lock()
			r.planning = false
			r.mu.Unlock()
		}()
		if r.running {
			// The playhead left the running window: the session's own
			// run is cancelled before anything else.
			r.endRunLocked(position)
			facts.run = r.run
		}
		// Only a run that can be confirmed sets the cap, on its own source
		// and config, so it never reaches another source or config.
		in.capped = r.capped && r.capGen == g && r.capVersion == version
	}
	r.mu.Unlock()
	if in.direct {
		// Both reserve workers busy: nothing could start, so do not read
		// the cache limit for it.
		m.mu.Lock()
		busy := m.reserveActive >= 2
		m.mu.Unlock()
		if busy {
			return
		}
		in.cacheLimit, in.holders = m.reserveCacheLimit(), m.directReserveHolders(s)
	}
	plan := planReserve(in)
	lo, n, until := plan.lo, plan.n, plan.until
	if n <= 0 || until <= position {
		if in.direct {
			// Nothing to plan (the cache share leaves nothing, or the
			// end is reached): wait a refill interval before reading the
			// cache limit again instead of planning on every report.
			if plan.short > 0 {
				m.log.Debug("source reserve limited by cache", "session", s.id, "position", position, "wantedBytes", plan.wanted, "shortBytes", plan.short, "plannedBytes", 0)
			}
			if !m.lockIfCurrent(s, facts) {
				return
			}
			if !r.waits(g, position, target, adaptiveReserve, in.direct) {
				r.endRunLocked(position)
				r.generation, r.direct = g, in.direct
				r.hold = addDuration(position, reserveRefill)
			}
			r.mu.Unlock()
		}
		return
	}
	// Against a cache that keeps nothing, each attempt is exactly the
	// request the previous sizing would have made, no sooner than it would
	// have made it: the first slice of a direct-play run is that request,
	// and when it keeps nothing its planned end gates the next attempt as
	// the previous window did. A running request is kept by the previous
	// rule applied to this reserve: from the start of the window of the
	// request the previous code would have made (the run's start for an
	// adaptive run) up to the later of the run's own planned end and that
	// window's end.
	first, firstFrom, keepFrom, keepUntil := plan, time.Duration(0), position, until
	if in.direct && !adaptiveReserve {
		prev := in
		prev.direct, prev.capped = false, false
		legacy := planReserve(prev)
		if legacy.n > 0 {
			keepFrom = min(position, legacy.until-reserveTarget(prev))
			keepUntil = max(until, legacy.until)
		}
		if durable != nil {
			first, firstFrom = legacy, legacy.until-reserveTarget(prev)
		}
	}
	firstLen := min(n, reserveSliceBytes)
	if first.n > 0 {
		firstLen = min(n, first.n)
	} else {
		first.until, firstFrom = 0, 0 // nothing to compare with: the hold alone
	}
	if !m.lockIfCurrent(s, facts) {
		return
	}
	if r.waits(g, position, target, adaptiveReserve, in.direct) {
		r.mu.Unlock()
		return
	}
	if r.cancel != nil {
		r.cancel()
	}
	withTimeout := context.WithTimeout
	if m.reserveTimeout != nil {
		withTimeout = m.reserveTimeout
	}
	ctx, cancel := withTimeout(core.WithWarmReadWindow(core.WithReadOrigin(g.ctx, "playback.reserve", "resume"), g.warmReads), deadline)
	r.run++
	token := r.run
	r.generation = g
	r.direct = in.direct
	r.from, r.until, r.hold, r.confirmed = position, until, 0, false
	r.mark, r.markFrom = 0, 0
	r.keepFrom, r.keepUntil = keepFrom, keepUntil
	r.running = true
	r.cancel = cancel
	r.mu.Unlock()
	abandon := func() {
		cancel()
		r.mu.Lock()
		if r.run == token {
			r.running = false
			r.until = position
		}
		r.mu.Unlock()
	}
	if !g.acquire() {
		abandon()
		return
	}
	m.mu.Lock()
	if m.closed || m.sessions[s.id] != s || m.reserveActive >= 2 {
		m.mu.Unlock()
		g.release()
		abandon()
		return
	}
	m.reserveActive++
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer func() { m.mu.Lock(); m.reserveActive--; m.mu.Unlock() }()
		defer cancel()
		defer g.release()
		// These are source-byte hints, not proof that output has been decoded
		// or received. RecoveryBuffer reports contiguous published segments.
		started := time.Now()
		m.log.Debug("source reserve planned", "session", s.id, "position", position, "offset", lo, "bytes", n, "until", until, "deadline", deadline, "indexPoints", len(tm.Points), "estimatedOffset", tm.OffsetAt(position))
		if plan.short > 0 {
			m.log.Debug("source reserve limited by cache", "session", s.id, "position", position, "wantedBytes", plan.wanted, "shortBytes", plan.short, "plannedBytes", n, "until", until)
		}
		var err error
		var kept int64 // bytes from lo confirmed on disk (durable runs)
		switch {
		case playbackPrefetch:
			err = source.PrefetchPlaybackRange(ctx, lo, n)
		case durable != nil:
			kept, err = r.confirmSlices(ctx, durable, g, token, lo, n, firstLen)
		default:
			err = m.deps.Engine.Prefetch(ctx, g.releaseID(), g.res.NZB, lo, n)
		}
		m.log.Debug("source reserve finished", "session", s.id, "release", g.releaseID(), "position", position,
			"bytes", n, "prefetch_ms", time.Since(started).Milliseconds(), "ok", err == nil)
		reason := reserveOutcome(ctx, err)
		// Not kept: a slice the durable check rejected, or the deadline
		// before anything was confirmed. The run's own cancellation is not.
		notKept := durable != nil && err != nil && reason != "cancelled" && (reason != "deadline" || kept == 0)
		if notKept {
			m.log.Debug("source reserve not stored", "session", s.id, "position", position, "plannedBytes", n, "keptBytes", kept, "reason", reason)
		}
		r.mu.Lock()
		if r.run == token {
			r.running = false
			switch {
			case err == nil:
			case kept > 0:
				r.until = max(position, min(until, in.reach(plan.end, lo, kept)))
			default:
				r.until = position
			}
			r.confirmed = r.until > position && (playbackPrefetch && err == nil || durable != nil)
			switch {
			case notKept:
				r.capped, r.capGen, r.capVersion = true, g, version
				r.hold = addDuration(position, reserveRefill)
				if kept == 0 {
					r.mark, r.markFrom = first.until, firstFrom
				}
			case r.confirmed:
				r.capped = false
			}
		}
		r.mu.Unlock()
	}()
}

// reserveSliceBytes is the most one durable check covers: the size of a
// whole run before time-based sizing. A run is a sequence of slices no
// larger, so no verification pass is larger than one.
const reserveSliceBytes = legacyReserveBytes

// confirmSlices runs the durable prefetch over [lo, lo+n) one slice at a
// time from lo, the first first bytes long and the rest at most
// reserveSliceBytes, each only after the one before was confirmed. Between
// slices it checks the context and that token is still the current run.
// It returns the bytes from lo confirmed on disk.
func (r *reserveState) confirmSlices(ctx context.Context, durable core.DurablePrefetcher, g *generation, token uint64, lo, n, first int64) (int64, error) {
	var kept int64
	for kept < n {
		if err := ctx.Err(); err != nil {
			return kept, err
		}
		r.mu.Lock()
		current := r.run == token
		r.mu.Unlock()
		if !current {
			return kept, errReserveReplaced
		}
		k := min(reserveSliceBytes, n-kept)
		if kept == 0 {
			k = min(first, n)
		}
		if err := durable.DurablePrefetch(ctx, g.releaseID(), g.res.NZB, lo+kept, k); err != nil {
			return kept, err
		}
		kept += k
	}
	return kept, nil
}

// reserveOutcome classifies how a run ended for the log; it never carries
// the error text, which can name files and articles. The durable check
// reports a write the cache refused as a segment not retained.
// Only the run's own context decides cancelled and deadline.
func reserveOutcome(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errReserveReplaced), errors.Is(ctx.Err(), context.Canceled):
		return "cancelled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "deadline"
	case strings.Contains(err.Error(), "not retained"):
		return "not retained"
	case errors.Is(err, segcache.ErrPoolFull):
		return "refused"
	}
	return "other"
}

// errReserveReplaced ends a run that is no longer the reserve's current one.
var errReserveReplaced = errors.New("source reserve replaced")

// endRunLocked cancels the run in flight, if any, so its completion no
// longer applies, and empties the window at position. Callers hold r.mu.
func (r *reserveState) endRunLocked(position time.Duration) {
	if r.cancel != nil {
		r.cancel()
	}
	if r.running {
		r.run++
	}
	r.cancel, r.running = nil, false
	r.from, r.until, r.confirmed = position, position, false
	r.mark, r.markFrom = 0, 0
}

// reserveFacts are what a reserve plan acts on: the reserve's run when the
// report started, and the source and policy it planned for.
type reserveFacts struct {
	run     uint64
	g       *generation
	direct  bool
	version uint64
}

// lockIfCurrent is the one gate before a plan changes the reserve. It
// reports whether the facts still hold: the same reserve run (pause, stop
// and every new run move it on), the session still playing, the same
// source, policy and reserve config. On true it returns with r.mu held.
// The encoder lookup can block, so it is made before the locks: an encoder
// that attaches after it, with no decision change, passes until its own
// first report replaces the run. The rest is read under the session lock,
// taken before the reserve lock as everywhere else.
func (m *Manager) lockIfCurrent(s *session, f reserveFacts) bool {
	encoder := false
	if m.deps.HLSLookup != nil {
		hls, ok := m.deps.HLSLookup(s.id)
		encoder = ok && hls != nil
	}
	s.mu.Lock()
	ok := s.viewerState == "playing" && s.cur == f.g && (!encoder && s.decidesDirectPlayLocked()) == f.direct
	s.reserve.mu.Lock()
	s.mu.Unlock()
	if ok && s.reserve.run == f.run && m.reserveConfigVersion.Load() == f.version {
		return true
	}
	s.reserve.mu.Unlock()
	return false
}

// localPayloadMagic starts a local-file payload (internal/plugins/adapters).
const localPayloadMagic = "ETHER-LOCAL/1\n"

// reserveConfirmable reports whether a reserve for rel can be confirmed
// through the engine's durable prefetch: a Usenet release. A local file, a
// debrid payload or a stream link keeps the unconfirmed prefetch.
func reserveConfirmable(rel core.Release, payload []byte) bool {
	return rel.Protocol == core.ProtocolUsenet && len(payload) > 0 && !bytes.HasPrefix(payload, []byte(localPayloadMagic))
}

// reserveRefill is how much of a held window may play before the next run;
// a refused or empty attempt waits as long before the next one.
const reserveRefill = 30 * time.Second

// waits reports whether the held reserve still covers a report at position:
// a run is in flight in its window, too little of the window has played, or
// a refused or empty attempt is holding off. Callers hold r.mu.
func (r *reserveState) waits(g *generation, position, target time.Duration, adaptive, direct bool) bool {
	if r.generation != g || r.direct != direct {
		return false // a window is reused only by the source and policy that built it
	}
	if direct && position >= r.from && position < r.hold {
		return true
	}
	if direct && position >= r.markFrom && position < r.mark && addDuration(position, reserveRefill) <= r.mark {
		return true // the previous gate for the attempt that kept nothing
	}
	from, until, refill := r.until-target, r.until, reserveRefill
	if adaptive || direct {
		// A direct-play target can be minutes longer than the lead a
		// limited run reached: only the run's own window is covered.
		from = r.from
	}
	if direct && r.running {
		// A running request is kept from where the previous code's window
		// for its first slice began to the later of its planned end and
		// that window's end, both recorded at dispatch.
		from, until = min(from, r.keepFrom), r.keepUntil
	}
	if adaptive {
		refill = min(refill, (r.until-r.from)/2)
	}
	return position >= from && position < until && (r.running || addDuration(position, refill) <= until)
}

// legacyReserveBytes bounds a reserve outside direct play. Encoded output
// keeps its own buffer, so those reserves keep the handoff-sized lead.
const legacyReserveBytes = int64(256 << 20)

// reserveCacheShare is the share the Usenet play-ahead loop already uses
// (playCacheShare in internal/stream): each direct-play run plans at most
// the cache limit / (4 x direct-play reserves) when it starts. Shares are
// fixed per run, so the reserves together can exceed a quarter for a
// while. A playing release is pinned and cannot be evicted.
const reserveCacheShare = 4

// reserveInput is everything planReserve reads; it has no clock.
type reserveInput struct {
	tm                 TimeMap
	duration, position time.Duration
	floor              time.Duration // handoff-derived lead, 90 s to 2 min
	readAhead          time.Duration // the owner's playback read-ahead; 0 is off
	direct             bool          // direct play: the lead follows readAhead
	exact              bool          // playback-range source: start at the playhead
	cacheLimit         int64         // UsageLimit: -1 unbounded, 0 retains nothing
	holders            int           // direct-play reserves sharing the cache, this one included
	chunks             int           // debrid read-ahead chunks: <0 off, 0 adaptive, >0 fixed
	chunkBytes         int64
	budget             func(int64) int64 // delivery-reporting sources: sourceReserveBudget
	capped             bool              // the last run was not kept on disk: at most legacyReserveBytes
}

// reservePlan is one reserve run: the source bytes [lo, lo+n) and the media
// time they actually reach.
type reservePlan struct {
	lo, n         int64
	target, until time.Duration
	end           time.Duration // where the target ends: min(duration, position+target)
	wanted        int64         // forward bytes from the playhead to the target
	short         int64         // forward bytes the cache share left out
}

// planReserve sizes a source reserve from time, not from a fixed byte count.
//
//   - Off (read-ahead zero, debrid read-ahead disabled, unknown duration): nothing.
//   - Direct play: target = max(floor, readAhead). The forward bytes are the
//     time-map delta from the playhead to min(duration, position+target), so
//     variable bitrate is followed. The request is bounded by the cache share
//     and by the owner's fixed debrid read-ahead when one is set; there is no
//     other byte cap. A source that reports delivery still passes the result
//     through sourceReserveBudget.
//   - Anything else keeps target = min(floor, readAhead) within 256 MiB.
//
// The request starts at the warm offset (the exact playhead for playback-range
// sources) and ends 4 s past the target. That slack and tail are paid from the
// same limit but never counted as lead: until is the time the planned bytes
// reach, clamped to the target, never the unachieved target itself.
func planReserve(in reserveInput) reservePlan {
	var p reservePlan
	if in.readAhead <= 0 || in.chunks < 0 || in.duration <= 0 {
		return p
	}
	if in.direct {
		in.position = max(0, in.position)
	}
	limit, cache := legacyReserveBytes, int64(-1)
	p.target = reserveTarget(in)
	if in.direct {
		limit = -1
		cache = reserveCacheBytes(in.cacheLimit, in.holders)
	}

	if in.chunks > 0 {
		chunk := in.chunkBytes
		if chunk <= 0 {
			chunk = 8 << 20
		}
		switch {
		case in.direct:
			limit = chunk * min(int64(in.chunks), math.MaxInt64/chunk)
		case chunk < limit:
			limit = min(limit, chunk*min(int64(in.chunks), limit/chunk))
		}
	}
	if in.capped && in.chunks <= 0 {
		// Against a cache that keeps refusing, cost no more than the
		// previous fixed cap until a run is kept again. An owner's fixed
		// debrid limit is never lowered by it.
		limit = minLimit(limit, legacyReserveBytes)
	}
	end := min(in.duration, addDuration(in.position, p.target))
	p.end = end
	cur := in.tm.OffsetAt(in.position)
	p.wanted = max(0, in.tm.OffsetAt(end)-cur)
	if in.direct && end >= in.duration {
		// A target past the end wants the rest of the file, the same span
		// the request covers.
		p.wanted = max(0, in.tm.Size-cur)
	}
	forward := func(lo, n int64) int64 { return min(p.wanted, max(0, lo+n-cur)) }
	p.lo, p.n = in.span(end, minLimit(limit, cache))
	if cache >= 0 {
		lo, n := in.span(end, limit)
		p.short = max(0, forward(lo, n)-forward(p.lo, p.n))
	}
	p.until = in.reach(end, p.lo, p.n)
	return p
}

// reach is the media time the bytes [lo, lo+n) reach toward end.
func (in reserveInput) reach(end time.Duration, lo, n int64) time.Duration {
	switch {
	case n <= 0:
		return 0
	case in.direct && lo+n >= in.tm.Size:
		// The rest of the file: the lead reaches the end whatever the
		// time map says the last byte maps to.
		return end
	}
	t := min(end, in.tm.TimeAt(lo+n))
	if in.direct && end >= in.duration && in.duration < in.tm.Duration {
		// The media ends before its time map, so the map's times near the
		// end overstate it and only the end of the file reaches the
		// media's end. Take the earlier of the map's time and the
		// remaining time spread over the remaining bytes, so the figure
		// never falls as bytes grow. A map that covers the media answers
		// alone.
		cur := in.tm.OffsetAt(in.position)
		var spread time.Duration
		if rest := in.tm.Size - cur; rest > 0 && lo+n > cur {
			spread = time.Duration(float64(end-in.position) * float64(lo+n-cur) / float64(rest))
		}
		t = min(t, in.position+spread, end-time.Nanosecond)
	}
	return t
}

// reserveTarget is the lead a reserve aims for: the owner's read-ahead above
// the handoff floor in direct play, the smaller of the two otherwise.
func reserveTarget(in reserveInput) time.Duration {
	if in.direct {
		return max(in.floor, in.readAhead)
	}
	return min(in.floor, in.readAhead)
}

// addDuration adds without wrapping past the largest duration.
func addDuration(a, b time.Duration) time.Duration {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// span is the request for a lead ending at end within limit (-1 is none).
func (in reserveInput) span(end time.Duration, limit int64) (lo, n int64) {
	cur := in.tm.OffsetAt(in.position)
	lo = cur
	if !in.exact {
		lo = in.tm.WarmOffsetAt(in.position)
	}
	hi := in.tm.OffsetAt(min(in.duration, addDuration(end, 4*time.Second)))
	if in.direct && end >= in.duration {
		// A direct-play target past the end takes the remaining bytes,
		// not the offset of a clamped time.
		hi = in.tm.Size
	}
	if limit < 0 {
		limit = max(0, hi-lo)
	}
	if in.budget != nil {
		limit = in.budget(limit)
	}
	// A small reserve must still reach the current position.
	if cur-lo >= limit {
		lo = cur
	}
	return lo, min(max(0, hi-lo), limit)
}

// minLimit is the smaller of two byte limits where -1 means none.
func minLimit(a, b int64) int64 {
	switch {
	case a < 0:
		return b
	case b < 0:
		return a
	}
	return min(a, b)
}

// reserveCacheBytes is one direct-play reserve's share of the cache limit.
func reserveCacheBytes(limit int64, holders int) int64 {
	if limit <= 0 {
		return limit
	}
	return limit / reserveCacheShare / int64(max(1, holders))
}

// reserveDirectPlay reports whether the viewer reads the source as it is. An
// encoder session (HLS or progressive remux) keeps its own buffer.
func (m *Manager) reserveDirectPlay(s *session) bool {
	if m.deps.HLSLookup != nil {
		if hls, ok := m.deps.HLSLookup(s.id); ok && hls != nil {
			return false
		}
	}
	return s.decidesDirectPlay()
}

// decidesDirectPlay reports whether the session's delivery decision is
// direct play or not made yet.
func (s *session) decidesDirectPlay() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.decidesDirectPlayLocked()
}

func (s *session) decidesDirectPlayLocked() bool {
	return s.decision == "" || s.decision == core.DecisionDirectPlay
}

// reserveCacheLimit reads what the cache may hold from its in-memory limit:
// the budget, or the free-space floor's cap when lower. Admission on each
// write stays the real enforcement.
func (m *Manager) reserveCacheLimit() int64 {
	if l, ok := m.deps.Cache.(core.SegmentCacheLimit); ok {
		return l.UsageLimit()
	}
	if _, budget := m.deps.Cache.Usage(); budget > 0 {
		return budget
	}
	return -1 // Usage reports zero for unlimited
}

// directReserveHolders counts the direct-play reserves sharing the cache,
// this session's included: a session counts while its reserve holds or
// fetches a window for its current source and it still plays directly.
func (m *Manager) directReserveHolders(s *session) int {
	m.mu.Lock()
	others := make([]*session, 0, len(m.sessions))
	for _, other := range m.sessions {
		if other != s {
			others = append(others, other)
		}
	}
	m.mu.Unlock()
	n := 1
	for _, other := range others {
		if other.reserve.directFor(other.current()) && m.reserveDirectPlay(other) {
			n++
		}
	}
	return n
}

// directFor reports whether the reserve holds or fetches a direct-play
// window for generation g.
func (r *reserveState) directFor(g *generation) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return g != nil && r.generation == g && r.direct && (r.running || r.until > r.from)
}

// sourceReserveBudget gives a cold source a small initial reserve, then sizes
// later work for both the file's input bitrate and recent network delivery.
func sourceReserveBudget(limit int64, media, rate float64) (int64, time.Duration) {
	const deadline = 18 * time.Second
	if rate <= 0 {
		return min(limit, 8<<20), deadline
	}
	bytes := rate * deadline.Seconds() * downFailoverHeadroom
	if media > 0 {
		bytes = min(bytes, media*deadline.Seconds())
	}
	return min(limit, int64(bytes)), deadline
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
