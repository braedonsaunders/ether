package stream

import "time"

// indexedCache answers from the cache's index alone: no disk, no eviction
// order, nothing discovered.
type indexedCache interface {
	IndexedSegmentSize(releaseID string, segment int) (int64, bool)
	IndexTells() bool // false: a miss says nothing
}

const (
	// keptFresh is how long an answer of BufferedFrom stands before the next
	// question has it checked again, and keptStands how long it is given out.
	keptFresh  = 2 * time.Second
	keptStands = 30 * time.Second
)

// keptRun is what a check found on disk for one session: [from, until).
type keptRun struct {
	from, until int64
	at          time.Time
}

// BufferedFrom implements core.PlayheadBufferSource. It answers from the last
// check for this session and starts the next one in the background: looking up
// thousands of articles, or another listing for the first time, must not hold
// up a list of sessions.
//
// Unlike BufferedAhead, which says how far the read-ahead of the last reader
// got, it leaves out an article whose write the cache refused or that it
// evicted since.
func (s *source) BufferedFrom(playID string, from int64) (int64, bool) {
	t := s.sessions.get(playID)
	if t == nil || from < 0 {
		return 0, false
	}
	run, now := t.kept.Load(), time.Now()
	if run == nil || from < run.from || now.Sub(run.at) >= keptFresh {
		s.checkKept(t, from)
	}
	if run == nil || from < run.from || now.Sub(run.at) >= keptStands {
		return 0, false
	}
	return max(0, run.until-from), true
}

// checkKept looks up what is kept from there on for t, one check at a time.
func (s *source) checkKept(t *sessionTally, from int64) {
	if !t.checking.CompareAndSwap(false, true) {
		return
	}
	s.e.mu.Lock()
	defer s.e.mu.Unlock()
	if s.e.closed {
		return
	}
	s.e.wg.Go(func() {
		defer t.checking.Store(false)
		n, ok := s.keptFrom(from)
		if !ok {
			t.kept.Store(nil)
			return
		}
		t.kept.Store(&keptRun{from, from + n, time.Now()})
	})
}

// keptFrom returns the contiguous bytes from there that the disk cache can
// serve; false when the source cannot tell.
func (s *source) keptFrom(from int64) (n int64, ok bool) {
	cache, ok := s.e.cache.(indexedCache)
	layout := s.plan.layout()
	if !ok || !cache.IndexTells() || layout == nil || s.releaseID == "" || s.plan.encrypted != nil {
		return 0, false
	}
	to := s.plan.beforeRARGap(from, s.plan.size)
	for _, pc := range layout.pieces(from, to-from) {
		if !s.plan.isVerified(pc.vol) {
			break // its bytes may turn out to lie elsewhere
		}
		pf := s.plan.vols[pc.vol]
		next, end := pc.off, pc.off+pc.n
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			// An article's range is an estimate until it is read. The slots
			// follow each other all the same.
			_, slotEnd, _ := pf.rangeOf(i)
			if slotEnd <= next {
				continue
			}
			if !s.holdsSlot(cache, pf, i) {
				return n, true
			}
			slotEnd = min(slotEnd, end)
			n, next = n+slotEnd-next, slotEnd
		}
		if next < end {
			break
		}
	}
	return n, true
}

// holdsSlot reports whether a reader finds slot i on disk, under this listing
// or, as coveredByOtherListing has it, under another one of the same file.
func (s *source) holdsSlot(cache indexedCache, pf *postedFile, i int) bool {
	if n, ok := cache.IndexedSegmentSize(s.releaseID, pf.cacheSlot(i)); ok &&
		(n != spanRefSize || s.holdsSpan(cache, pf, i)) {
		return true
	}
	if i >= pf.file.SegmentCount() {
		return false
	}
	for _, home := range s.e.homes.others(pf, s.releaseID) {
		// References stay with their own listing.
		if n, ok := cache.IndexedSegmentSize(home.cacheID, home.segBase+i); ok && n != spanRefSize {
			return true
		}
	}
	return false
}

// holdsSpan reports whether the repaired span that slot i refers to is still
// there. It is in the first slot of the run of references, and evicted apart
// from them. An ordinary article stored there since is too short to reach i.
func (s *source) holdsSpan(cache indexedCache, pf *postedFile, i int) bool {
	_, end, _ := pf.rangeOf(i)
	for first := i - 1; first >= 0; first-- {
		n, ok := cache.IndexedSegmentSize(s.releaseID, pf.cacheSlot(first))
		if !ok {
			return false
		}
		if n != spanRefSize {
			begin, _, _ := pf.rangeOf(first)
			return n >= end-begin
		}
	}
	return false
}
