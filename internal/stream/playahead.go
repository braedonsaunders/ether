package stream

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Playback read-ahead keeps minutes of the title being played downloaded into
// the disk segment cache ahead of its reader, so a provider that stalls for
// tens of seconds does not stall the viewer. The in-memory read-ahead
// (source.go) covers seconds; this covers Engine.playAhead of media time,
// sized from the media demand playback reports after probing.
//
// It runs one loop per playing source at core.PriorityPrefetch, the lane the
// connection pool caps at a share of each provider's connections and never
// grants while a viewer's or read-ahead request waits, so it uses spare
// capacity without delaying demand reads, first bytes or seeks. Fetched
// segments go to disk only (never the hot buffer). It is driven by demand
// reads: a reader that stops reading (pause, session end) stops it within one
// batch or chunk, and Close cancels it. All playing sources together keep at
// most a quarter of the cache's limit (budget or free-space floor) ahead.
//
// For direct play, playback keeps a goal up to date (SetReadAheadGoal): the
// byte range from the playhead to the read-ahead target, sized with the
// title's time map. For a reader inside it the goal caps the fill, and the
// part beyond the depth above (the extension) is bounded by this source's
// share of the room the cache can admit without evicting
// (core.SegmentCacheRoom): planned end = min(goal end, max(depth end,
// uncovered start + room share)). Unknown or no room leaves the depth as it
// is; the depth itself is admitted as always. A write refused by admission
// (core.ErrCacheRefused) during the extension stops the extension for that
// goal until the cache reports more room than it had then. A reader inside a
// goal needs no minimum consumption to start, and a source holding a goal
// reports as buffered only what the disk cache was confirmed to hold,
// contiguous from the reader (advanceKept).
//
// With the default streaming parallelism (usenet.readAheadParallel and
// prefetchParallel left untouched) it fetches in batches (playAheadBatch):
// up to playBatch at a time, PrefetchParallel articles at once, and the next
// batch starts once the whole batch has finished. A seek cancels the batch.
//
// When the owner raises the parallelism it fetches through a rolling window
// (playAheadRun): up to the play-ahead parallelism of small chunks
// (playChunk) are in flight at once, each fetched article by article, and a
// freed slot takes the next chunk straight away. One slow article only holds
// its own chunk, so the other slots keep the provider connections busy
// instead of idling until a whole batch has finished. Coverage (playNext)
// advances over the completed chunks in offset order. The window reaches at
// most playMaxSpans chunks past the oldest one still in flight. A seek
// cancels the chunks still in flight for the old position.
//
// Canceled work stays inside the fill's limit: a canceled article fetch
// ends at once, but a cache write already under way is finished before its
// slot is free again (rangeOpts.drain), so quick seeks cannot pile up writes
// holding their payloads.

const (
	// playMinConsumed is how much a reader must have read sequentially
	// before it counts as playback rather than a probe or an index read
	// (capped at playMinMedia of media for low bitrates).
	playMinConsumed = 16 << 20
	playMinMedia    = 15 * time.Second
	// playIdle stops read-ahead for a reader that has not read for this
	// long (a long pause or an abandoned seek position).
	playIdle = 3 * time.Minute
	// playBatch is the most one batch fetches before the target is
	// re-planned (default parallelism).
	playBatch = 64 << 20
	// playChunk is one rolling-window unit: a few articles fetched in order
	// by one slot.
	playChunk = 4 << 20
	// playMaxSpans bounds a rolling window: while its oldest chunk is still
	// in flight it dispatches at most this many chunks (256 MiB) from it, so
	// a stalled article bounds both the bookkeeping and how much is fetched
	// that coverage cannot yet count.
	playMaxSpans = 64
	// playReplan bounds how long a run waits for a slot before it looks at
	// the reader's position again.
	playReplan = time.Second
	// playLowWater (or an eighth of a smaller depth) avoids starting a run
	// for every article the reader consumes.
	playLowWater = 8 << 20
	// playCacheShare: all playing sources together hold at most
	// 1/playCacheShare of the cache limit ahead of their readers.
	playCacheShare = 4
	playMaxBytes   = 512 << 20
	// playBackoff pauses a loop after a fetch error other than a missing
	// article, so a broken provider is not hammered.
	playBackoff = 10 * time.Second
)

// readAheadGoal is the direct-play goal playback keeps up to date. One
// object lives from the first goal until playback withdraws it: span moves
// with each report, and refused holds 1 + the room when the cache refused
// the extension (0: none) for that lifetime.
type readAheadGoal struct {
	span    atomic.Pointer[goalSpan]
	refused atomic.Int64
}

// goalSpan: fill to end while the reader is inside [from, end).
type goalSpan struct{ from, end int64 }

func (g *goalSpan) holds(off int64) bool { return g != nil && g.from <= off && off < g.end }

// errNotStored ends an extension the cache's admission refused.
var errNotStored = errors.New("stream: segment refused by the cache")

// SetReadAheadGoal implements core.ReadAheadGoalSetter. from is the
// playhead's offset and end the goal's; end <= from withdraws the goal, and
// running work toward it stops within playReplan. It reports false when
// there is no cache to fill.
func (s *source) SetReadAheadGoal(from, end int64) bool {
	if s.e.cache == nil {
		return false
	}
	if end <= from {
		s.playGoal.Store(nil)
		return true
	}
	span := &goalSpan{from: max(from, 0), end: end}
	g := s.playGoal.Load()
	if g == nil {
		g = &readAheadGoal{}
		g.span.Store(span)
		s.playGoal.Store(g)
		s.kickPlayAhead()
		return true
	}
	if old := g.span.Swap(span); old == nil || end > old.end {
		s.kickPlayAhead()
	}
	return true
}

// goalRoom is this source's share of the room the cache can admit now.
func (s *source) goalRoom() int64 {
	return s.admissibleRoom() / max(1, s.e.activePlayers())
}

// admissibleRoom is the cache's admissible room, 0 when unknown.
func (s *source) admissibleRoom() int64 {
	r, ok := s.e.cache.(core.SegmentCacheRoom)
	if !ok {
		return 0
	}
	return max(0, r.AdmissibleRoom())
}

// UpdatePlaybackReadAhead changes the media time playing sources keep
// downloaded ahead (0 = off). Running loops pick it up on their next plan.
func (e *Engine) UpdatePlaybackReadAhead(d time.Duration) {
	e.playAhead.Store(int64(max(d, 0)))
}

func (e *Engine) playbackReadAhead() time.Duration { return time.Duration(e.playAhead.Load()) }

// SetPlaybackDuration implements core.PlaybackDurationSetter: the source's
// average bitrate (size over running time) turns minutes into bytes.
func (s *source) SetPlaybackDuration(d time.Duration) {
	if d <= 0 || s.plan.size <= 0 {
		return
	}
	s.SetPlaybackRate(max(int64(float64(s.plan.size)/d.Seconds()), 1))
}

func (s *source) SetPlaybackRate(bytesPerSecond int64) {
	for current := s.playRate.Load(); bytesPerSecond > current; current = s.playRate.Load() {
		if s.playRate.CompareAndSwap(current, bytesPerSecond) {
			s.growAllPlayingWindows()
			s.kickPlayAhead()
			return
		}
	}
}

// SetPlaybackPaused suspends speculative near and far Usenet read-ahead while
// the viewer is paused, and resumes filling when playback resumes.
func (s *source) SetPlaybackPaused(paused bool) {
	if paused {
		s.playPaused.Store(true)
		s.mu.Lock()
		cancel := s.playPauseCancel
		s.playPauseCancel = nil
		s.raPending = false
		for _, c := range s.cursors {
			c.frontier = min(c.frontier, max(c.scheduled, c.next))
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	if !s.playPaused.Swap(false) {
		return
	}
	now := time.Now()
	s.lastRead.Store(now.UnixNano())
	s.mu.Lock()
	for _, c := range s.cursors {
		c.used = now
	}
	s.mu.Unlock()
	s.kickReadAhead()
	s.kickPlayAhead()
}

// ReleasePausedBuffers stops read-ahead and drops unread in-memory article
// buffers once an idle paused session transitions to away.
func (s *source) ReleasePausedBuffers() {
	s.SetPlaybackPaused(true)
	s.mu.Lock()
	s.cursors = nil
	s.mu.Unlock()
	if s.e == nil || s.rel == nil {
		return
	}
	s.e.mu.Lock()
	sole := s.rel.refs <= 1
	s.e.mu.Unlock()
	if sole {
		s.e.hot.dropRelease(s.rel.digest)
	}
}

func (s *source) beginPlayAheadContext() (context.Context, context.CancelFunc, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil || s.playPaused.Load() {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.playPauseCancel = cancel
	return ctx, func() {
		cancel()
		s.mu.Lock()
		s.playPauseCancel = nil
		s.mu.Unlock()
	}, true
}

// kickPlayAhead wakes (starting once) the playback read-ahead loop.
func (s *source) kickPlayAhead() {
	if s.playPaused.Load() || s.playRate.Load() <= 0 || s.e.cache == nil || s.e.playbackReadAhead() <= 0 {
		return
	}
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if !s.playRunning {
		s.playRunning = true
		s.raWG.Add(1) // under mu with closed unset: Close has not started waiting
		go s.playAheadLoop()
	}
	s.mu.Unlock()
	select {
	case s.playWake <- struct{}{}:
	default:
	}
}

func (s *source) playAheadLoop() {
	defer s.raWG.Done()
	s.e.playSources.Store(s, struct{}{})
	defer s.e.playSources.Delete(s)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.playWake:
		}
		for {
			var again bool
			var err error
			if s.e.rollingPlayAhead() {
				again, err = s.playAheadRun()
			} else {
				again, err = s.playAheadBatch()
			}
			if s.ctx.Err() != nil {
				return
			}
			if errors.Is(err, errNotStored) {
				// Room is the cache's to report; the depth goes on at the
				// next wake.
				break
			}
			if err != nil {
				if debuggate.Enabled(s.ctx, s.e.log) {
					s.e.log.Debug("playback read-ahead failed", "outcome", logredact.ErrorKind(err))
				}
				t := time.NewTimer(playBackoff)
				select {
				case <-s.ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
				continue
			}
			if !again {
				break
			}
		}
	}
}

// playAheadBatch fetches the next batch of the target, at most playBatch,
// with PrefetchParallel articles at once, and reports whether to plan the
// next one. Missing articles are left to the reader's repair path, while
// transient/backoff errors keep the batch eligible for retry once providers
// recover instead of falsely inflating BufferedAhead.
//
// Like a rolling run, the batch is canceled when another reader becomes the
// target (a seek: again reports that a new batch should start at once) or
// there is no target any more, so a stalled article of the old position
// does not keep the new one from being filled.
func (s *source) playAheadBatch() (again bool, err error) {
	t, ok := s.playPlan()
	if !ok {
		return false, nil
	}
	c, from, to := t.c, t.from, t.to
	s.logGoalShortfall(t)
	if from < t.ext {
		to = t.ext // the depth, then the extension in batches of its own
	}
	to = min(to, from+playBatch)
	parallel := max(1, min(s.e.prefetchParallel(), s.raLimit()/2))
	batchCtx, cancel, ok := s.beginPlayAheadContext()
	if !ok {
		return false, nil
	}
	defer cancel()
	plan := t
	moved := make(chan bool, 1) // the target moved or the goal was withdrawn: whether to start again
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(playReplan)
		defer t.Stop()
		for {
			select {
			case <-batchCtx.Done():
				return
			case <-t.C:
				s.advanceKept(c)
				if cur, ok := s.playTarget(); !ok || cur.c != c || cur.goal != plan.goal {
					moved <- ok
					cancel()
					return
				}
			}
		}
	}()
	err = s.e.prefetchRangeN(batchCtx, s.rel, s.plan, s.fo.cacheID, from, to-from, s.playAheadFetchOpts(batchCtx, c, parallel, t.goal != nil && from >= t.ext))
	cancel()
	<-watched
	s.advanceKept(c)
	if s.ctx.Err() != nil {
		return false, s.ctx.Err()
	}
	select {
	case again := <-moved:
		return again, nil
	default:
	}
	if s.playPaused.Load() {
		return false, nil
	}
	if errors.Is(err, errNotStored) {
		s.noteRefused(t.goal)
		return false, err
	}
	if err != nil && !isMissing(err) {
		return false, err
	}
	s.mu.Lock()
	c.playNext = max(c.playNext, to)
	s.mu.Unlock()
	return true, nil
}

// playSpan is one dispatched chunk of a run, or a gap the reader already
// passed (done from the start).
type playSpan struct {
	from, to int64
	done     bool
	// passed: the reader read past the chunk while it was in flight. It no
	// longer holds coverage back, its fetch is canceled and its outcome
	// ignored.
	passed bool
	cancel context.CancelFunc
}

// playAheadRun fills the target ahead of one reader through a rolling window
// of chunk fetches, following the target as the reader moves, and returns
// once the target is covered and nothing is in flight.
//
// A run ends early, canceling its chunks still in flight (what they already
// downloaded stays on disk), when:
//   - another reader becomes the most recent (a seek): again reports that a
//     new run should start at once. The chunks only fetch ahead of a
//     position nobody reads any more, and would hold provider connections
//     and delay the run for the new position. A canceled chunk only
//     detaches this run's wait: a viewer's read never joins a background
//     flight, so it is not affected;
//   - there is no target any more (the reader paused past playIdle, the
//     buffer was turned off);
//   - a chunk fails with an error other than a missing article: err reports
//     it, the loop backs off, and coverage stops before that chunk so it is
//     retried once providers recover.
func (s *source) playAheadRun() (again bool, err error) {
	plan, ok := s.playPlan()
	if !ok {
		return false, nil
	}
	c, from := plan.c, plan.from
	s.logGoalShortfall(plan)
	runCtx, cancelRun, ok := s.beginPlayAheadContext()
	if !ok {
		return false, nil
	}
	var (
		mu       sync.Mutex
		spans    []*playSpan
		inflight int
		failed   error
		wg       sync.WaitGroup
	)
	defer func() {
		cancelRun()
		wg.Wait()
	}()
	freed := make(chan struct{}, 1)
	// advance moves coverage over the completed chunks at the front; mu held.
	advance := func() {
		n := 0
		for n < len(spans) && spans[n].done {
			n++
		}
		if n == 0 {
			return
		}
		upTo := spans[n-1].to
		spans = spans[n:]
		s.mu.Lock()
		c.playNext = max(c.playNext, upTo)
		s.mu.Unlock()
	}
	// A run starts at least this much past the coverage (playPlan); later
	// chunks are no smaller, except at the end of the file, so a reader
	// moving on does not dispatch a one-article chunk every re-plan.
	minChunk := max(1, min(int64(playChunk), int64(playLowWater), s.playAheadBytes()/8))
	next := from
	for {
		s.advanceKept(c)
		tg, ok := s.playTarget()
		if !ok {
			return false, s.ctx.Err()
		}
		if tg.c != c || tg.goal != plan.goal {
			return true, nil // a seek, or the goal was withdrawn
		}
		pfrom, pto := tg.from, tg.to
		s.mu.Lock()
		reader := c.next
		s.mu.Unlock()
		mu.Lock()
		if failed != nil {
			mu.Unlock()
			if s.playPaused.Load() {
				return false, nil
			}
			if errors.Is(failed, errNotStored) {
				s.noteRefused(plan.goal)
			}
			return false, failed
		}
		busy, pending := inflight, len(spans)
		// Chunks the reader itself has read past no longer count.
		for _, sp := range spans {
			if !sp.done && sp.to <= reader {
				sp.done, sp.passed = true, true
				sp.cancel()
			}
		}
		if pfrom > next {
			// The reader's in-memory window already covers this. Consecutive
			// gaps share one record, so a reader moving on while the oldest
			// chunk stalls does not grow the bookkeeping. (Only a gap: a
			// chunk's bounds stay fixed for its fetch.)
			if n := len(spans); n > 0 && spans[n-1].cancel == nil && spans[n-1].to == next {
				spans[n-1].to = pfrom
			} else {
				spans = append(spans, &playSpan{from: next, to: pfrom, done: true})
			}
			next = pfrom
		}
		advance()
		mu.Unlock()
		to := pto
		if next >= to || (to-next < minChunk && to < s.plan.size) {
			if busy == 0 {
				return false, nil
			}
		} else if busy < max(1, min(s.e.prefetchParallel(), s.raLimit()/2)) && pending < s.e.playMaxSpans {
			chunkCtx, cancel := context.WithCancel(runCtx)
			sp := &playSpan{from: next, to: min(next+playChunk, to), cancel: cancel}
			if next < tg.ext {
				sp.to = min(sp.to, tg.ext) // a chunk is all depth or all extension
			}
			stored := tg.goal != nil && sp.from >= tg.ext
			next = sp.to
			mu.Lock()
			spans = append(spans, sp)
			inflight++
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer cancel()
				// failFast: a failure ends the chunk (and the run) at once,
				// even with a stalled article after it in the chunk.
				ferr := s.e.prefetchRangeN(chunkCtx, s.rel, s.plan, s.fo.cacheID, sp.from, sp.to-sp.from, s.playAheadFetchOpts(chunkCtx, c, 1, stored))
				mu.Lock()
				inflight--
				switch {
				case sp.passed || runCtx.Err() != nil:
					// Read past, or the run is over: the outcome does not count.
				case ferr == nil || isMissing(ferr):
					// Missing articles are left to the reader's repair path.
					sp.done = true
					advance()
				case failed == nil:
					// Transient/backoff errors keep the chunk eligible for
					// retry instead of falsely inflating BufferedAhead.
					failed = ferr
				}
				mu.Unlock()
				select {
				case freed <- struct{}{}:
				default:
				}
			}()
			continue
		}
		t := time.NewTimer(playReplan)
		select {
		case <-s.ctx.Done():
		case <-freed:
		case <-t.C:
		}
		t.Stop()
		if s.ctx.Err() != nil {
			return false, s.ctx.Err()
		}
	}
}

// playAheadFetchOpts: stored marks extension work, which a refusal by the
// cache's admission ends (errNotStored); the depth handles writes as always.
func (s *source) playAheadFetchOpts(ctx context.Context, c *cursor, parallel int, stored bool) rangeOpts {
	return rangeOpts{
		parallel: parallel, meter: &s.meter, drain: true, failFast: true,
		missing: func(begin, end int64) bool { return s.reportReadAheadGap(ctx, c, begin, end) },
		stored:  stored,
	}
}

// noteRefused stops g's extension until the cache reports more room than it
// does now (playTarget).
func (s *source) noteRefused(g *readAheadGoal) {
	if g != nil {
		g.refused.Store(s.admissibleRoom() + 1)
	}
}

// advanceKept moves c's verified end over the articles the disk cache holds,
// contiguous from the reader, up to what the far or near read-ahead has
// scheduled (so the layout there is known). Demand and near reads write
// through to the cache, so the near window counts once it is on disk. It
// runs in the play-ahead loop only, and only for a source holding a goal.
func (s *source) advanceKept(c *cursor) {
	if s.playGoal.Load() == nil {
		return
	}
	s.mu.Lock()
	from := max(c.kept, c.next)
	to := min(max(c.playNext, min(c.frontier, c.scheduled)), s.plan.size)
	s.mu.Unlock()
	end := s.keptEnd(from, s.plan.beforeRARGap(from, to))
	s.mu.Lock()
	c.kept = max(end, c.kept)
	s.mu.Unlock()
}

// keptEnd is where the run of articles the disk cache holds, from from on,
// ends; at most to.
func (s *source) keptEnd(from, to int64) int64 {
	hc, ok := s.e.cache.(hasCache)
	if !ok || from >= to {
		return from
	}
	pieces, base := s.plan.fetchPiecesAt(from, to-from)
	for _, pc := range pieces {
		pf := s.plan.vols[pc.vol]
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			if hc.Has(s.fo.cacheID, pf.cacheSlot(i)) {
				continue
			}
			b, _, _ := pf.rangeOf(i)
			at := base + pc.bufOff + max(b, pc.off) - pc.off
			if p := s.plan.encrypted; p != nil {
				at -= (at + p.Encryption.Offset) % 16 // the block it starts in
			}
			return min(max(at, from), to)
		}
	}
	return to
}

// logGoalShortfall logs, once per run or batch, a goal the room cut short.
func (s *source) logGoalShortfall(t playRange) {
	if t.goal == nil || !debuggate.Enabled(s.ctx, s.e.log) {
		return
	}
	span := t.goal.span.Load()
	if span == nil {
		return
	}
	end := min(span.end, s.plan.size)
	if end <= t.to {
		return
	}
	s.mu.Lock()
	next := t.c.next
	s.mu.Unlock()
	s.e.log.Debug("playback read-ahead goal limited by cache room",
		"release_ref", logredact.Fingerprint(s.fo.cacheID),
		"wantedBytes", max(0, end-next), "plannedBytes", max(0, t.to-next), "shortBytes", end-t.to)
}

// playAheadBytes is the byte depth for one source: the configured media time
// at the source's bitrate, within its share of the cache limit.
func (s *source) playAheadBytes() int64 {
	d, rate := s.e.playbackReadAhead(), s.playRate.Load()
	if d <= 0 || rate <= 0 || s.e.cache == nil {
		return 0
	}
	want := int64(min(d.Seconds()*float64(rate), playMaxBytes))
	if l, ok := s.e.cache.(core.SegmentCacheLimit); ok {
		switch limit := l.UsageLimit(); {
		case limit == 0:
			return 0
		case limit > 0:
			want = min(want, limit/(playCacheShare*max(1, s.e.activePlayers())))
		}
	}
	return want
}

// activePlayers counts the sources sharing the read-ahead allowance: those
// with a demand read within playIdle. A paused viewer's source keeps its loop
// (and its session) but stops shrinking the depth of viewers still playing,
// and counts again as soon as it reads.
func (e *Engine) activePlayers() int64 {
	cutoff := time.Now().Add(-playIdle).UnixNano()
	var n int64
	e.playSources.Range(func(k, _ any) bool {
		if k.(*source).lastRead.Load() > cutoff {
			n++
		}
		return true
	})
	return n
}

// playRange is one plan: the reader, the uncovered part of its target
// [from, to), and for a reader inside a goal, the goal and ext, where the
// extension beyond the depth starts (to when there is none).
type playRange struct {
	c             *cursor
	from, to, ext int64
	goal          *readAheadGoal
}

// playPlan picks the reader to read ahead of (the most recently active one
// that is playing) and the range a new run starts on. It waits until the
// target has moved a low-water mark past the coverage, so a reader does not
// start a run for every article it consumes.
func (s *source) playPlan() (playRange, bool) {
	t, ok := s.playTarget()
	if !ok || t.to-t.from < min(playLowWater, s.playAheadBytes()/8) && t.to < s.plan.size || t.from >= t.to {
		return playRange{}, false
	}
	return t, true
}

// playTarget is the reader to read ahead of and the uncovered part of its
// target; from may reach to.
func (s *source) playTarget() (t playRange, ok bool) {
	if s.playPaused.Load() {
		return playRange{}, false
	}
	depth := s.playAheadBytes()
	if depth <= 0 {
		return playRange{}, false
	}
	goal := s.playGoal.Load()
	var span *goalSpan
	var room int64
	if goal != nil {
		span, room = goal.span.Load(), s.goalRoom()
		if r := goal.refused.Load(); r > 0 {
			if s.admissibleRoom() < r {
				room = 0 // refused: no extension until more room shows
			} else {
				goal.refused.CompareAndSwap(r, 0)
			}
		}
	}
	minConsumed := min(int64(playMinConsumed), max(int64(playMinMedia.Seconds()*float64(s.playRate.Load())), 1))
	now := time.Now()
	cutoff, share := s.readAheadShare(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return playRange{}, false
	}
	var c *cursor
	for _, cur := range s.cursors {
		// A reader inside a goal is playing: it needs no minimum consumption.
		if (cur.consumed >= minConsumed || span.holds(cur.next)) && now.Sub(cur.used) < playIdle && (c == nil || cur.used.After(c.used)) {
			c = cur
		}
	}
	if c == nil {
		return playRange{}, false
	}
	// The in-memory window right after the reader is the near read-ahead's.
	from := max(c.playNext, c.next)
	if c.used.After(cutoff) {
		from = max(from, c.next+min(c.window, share))
	}
	to := min(c.next+depth, s.plan.size)
	ext := to
	if span.holds(c.next) {
		// The goal caps; beyond the depth, no more new bytes than the room.
		end := min(span.end, s.plan.size)
		ext = min(to, end)
		to = min(end, max(to, from+room))
	} else {
		goal = nil
	}
	if end := s.plan.beforeRARGap(c.next, to); end < to {
		to = end
		from = min(from, to)
	}
	return playRange{c: c, from: from, to: to, ext: min(ext, to), goal: goal}, true
}
