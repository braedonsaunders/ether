package stream

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// diskWaitRead is how long a player with little ready waits for a stored article
	// before it is fetched as well. One with more waits for as much of it as can be
	// spared, up to diskWaitMost. Read-ahead waits as long as it takes: it is early.
	diskWaitRead = time.Second
	diskWaitMost = 15 * time.Second
	diskSpare    = 10 * time.Second // of what the player has, kept for the fetch
	// A disk for which players waited diskWaitSum within diskWaitWindow is left
	// alone for a while, then asked again beside a fetch until it answers within
	// diskQuick: after diskRestFirst, after diskRestLate when it brought the piece but
	// late, as one that has just woken up does, and after diskRest when it didn't. An
	// answer as quick as diskQuick is no wait. Neither is one behind many others from a
	// disk that brings what is played: that disk is only busy.
	diskWaitSum    = 3 * time.Second
	diskWaitWindow = 30 * time.Second
	diskRest       = 10 * time.Second
	diskRestFirst  = 3 * time.Second
	diskRestLate   = time.Second
	diskQuick      = 250 * time.Millisecond
	diskStep       = 100 * time.Millisecond // at most between two answers of such a disk
	// diskHanging bounds the reads the disk has not answered within diskHangs.
	diskHanging = 32
	diskHangs   = time.Second
)

// diskWait keeps players from waiting for the cache disk. A slow disk is only a
// loss while somebody waits for it: one that takes seconds to wake up costs a play
// with enough ready nothing.
type diskWait struct {
	mu       sync.Mutex
	hanging  int
	answered int64         // pieces it brought
	waited   time.Duration // in which some player waited, since began
	upTo     time.Time     // of that: how far it is counted
	began    time.Time
	until    time.Time     // left alone at least until then; zero while it is used
	asking   bool          // a read beside a fetch finds out whether it answers again
	left     chan struct{} // closed when the disk is left alone
	wake     func()        // read-ahead to the disk may go on
}

func newDiskWait(wake func()) *diskWait {
	return &diskWait{left: make(chan struct{}), wake: wake}
}

// rest leaves the disk alone from now on. Nobody has to read for the read-ahead to go
// on afterwards. d.mu must be held.
func (d *diskWait) rest(pause time.Duration) {
	d.until = time.Now().Add(pause)
	time.AfterFunc(pause, d.wake)
}

// rests reports whether read-ahead to the disk has to stand still, because the player
// would fetch again what it stores. It doesn't wait for the disk to answer: a film of
// which nothing is stored asks it nothing.
func (d *diskWait) rests() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return time.Now().Before(d.until)
}

// unused reports whether players do without the disk, from when it is left alone until
// it has answered one of them again. It asks the disk nothing.
func (d *diskWait) unused() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.until.IsZero() || d.hanging >= diskHanging
}

// noteWait counts what a player waited, and leaves the disk alone when it was too
// much. A player reads many pieces at once: the time counts once, however many of them
// waited in it. It reports whether it did so now.
func (d *diskWait) noteWait(took time.Duration, answered int64, step time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if took < diskQuick || took < time.Duration(d.answered-answered)*step {
		return false
	}
	now := time.Now()
	if now.Sub(d.began) > diskWaitWindow {
		d.began, d.waited = now, 0
	}
	from := now.Add(-took)
	if from.Before(d.upTo) {
		from = d.upTo
	}
	d.waited, d.upTo = d.waited+now.Sub(from), now
	if d.waited < diskWaitSum || !d.until.IsZero() {
		return false
	}
	d.waited = 0
	d.rest(diskRestFirst)
	close(d.left)
	return true
}

// begin decides how an article is looked for: wait for the disk, ask it beside a
// fetch, or not at all. An article that isn't stored can't show that a disk left
// alone answers again.
func (d *diskWait) begin(mayBeStored func() bool) (wait, ask bool, answered int64, left <-chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hanging >= diskHanging {
		return false, false, 0, nil
	}
	if !d.until.IsZero() {
		if d.asking || time.Now().Before(d.until) || !mayBeStored() {
			return false, false, 0, nil
		}
		d.asking = true
		return false, true, 0, nil
	}
	return true, false, d.answered, d.left
}

// read runs one read of the disk. Many at once are no sign of a disk that hangs:
// one counts as hanging only when it has no answer for a while.
func (d *diskWait) read(ctx context.Context, asked, stored bool, run func() *segData) *segData {
	began, ended, counted := time.Now(), false, false
	late := time.AfterFunc(diskHangs, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if !ended {
			counted = true
			d.hanging++
		}
	})
	seg := run()
	late.Stop()
	d.mu.Lock()
	ended = true
	brought := seg != nil // that a piece isn't stored is known without the disk
	if brought {
		d.answered++
	}
	if counted {
		d.hanging--
	}
	quick := time.Since(began) < diskQuick
	well := asked && brought && quick
	if asked {
		d.asking = false
	}
	switch {
	case well:
		d.until, d.left = time.Time{}, make(chan struct{})
	case asked && brought:
		d.rest(diskRestLate)
	case asked && (!quick || stored && ctx.Err() == nil):
		d.rest(diskRest)
	} // else it only wasn't there, or its reader left: the next one is asked for
	d.mu.Unlock()
	if well {
		d.wake()
	}
	return seg
}

// diskStep is how often the disk has to bring an article of this size for all that
// is played now.
func (e *Engine) diskStep(size int64) time.Duration {
	rate, cutoff := int64(0), time.Now().Add(-activeStreamWindow).UnixNano()
	e.sources.Range(func(k, _ any) bool {
		if s := k.(*source); s.isActiveAt(cutoff) {
			rate += s.playRate.Load()
		}
		return true
	})
	if size <= 0 || rate <= 0 {
		return diskStep
	}
	return min(diskStep, time.Duration(float64(size)/float64(rate)*float64(time.Second)))
}

// known reports whether the disk may hold slot i of pf, here or under another
// listing, and whether the cache's index says so. The index of a cache that servers
// share doesn't tell.
func (e *Engine) known(pf *postedFile, i, global int, cacheID string) (may, sure bool) {
	index, ok := e.cache.(listedCache)
	if tells, asks := e.cache.(interface{ IndexTells() bool }); !ok || asks && !tells.IndexTells() {
		return true, false
	}
	if index.Listed(cacheID, global) {
		return true, true
	}
	for _, home := range e.homes.others(pf, cacheID) {
		if index.Listed(home.cacheID, home.segBase+i) {
			return true, true
		}
	}
	return false, false
}

// readStored reads slot i of pf from the disk cache, from this listing's entries
// or another's.
func (e *Engine) readStored(ctx context.Context, pf *postedFile, i, global int, fo fetchOpts) *segData {
	seg, ok := e.cachedSegment(ctx, fo.cacheID, global, pf, i)
	if !ok {
		// Another indexer's listing of the same posting may hold it.
		seg, ok = e.sharedFileSegment(ctx, fo.cacheID, pf, i)
	}
	if !ok {
		return nil
	}
	return seg
}

// storedSegment looks for an article in the disk cache. With skipped it may still
// be there: the disk was not asked, or late brings its answer (nil: it is not).
func (e *Engine) storedSegment(ctx context.Context, pf *postedFile, i, global int, prio core.Priority, fo fetchOpts) (seg *segData, skipped bool, late <-chan *segData) {
	if fo.noHot || prio == core.PriorityPrefetch {
		return e.readStored(ctx, pf, i, global, fo), false, nil
	}
	sure := false
	wait, ask, answered, left := e.disk.begin(func() (may bool) {
		may, sure = e.known(pf, i, global, fo.cacheID)
		return may
	})
	if !wait && !ask {
		return nil, true, nil
	}
	answer := make(chan *segData, 1)
	began := time.Now()
	e.wg.Add(1) // run holds one: Close isn't waiting yet
	go func() {
		defer e.wg.Done()
		answer <- e.disk.read(ctx, ask, sure, func() *segData { return e.readStored(ctx, pf, i, global, fo) })
	}()
	if ask {
		return nil, true, answer
	}
	var limit <-chan time.Time
	if prio == core.PriorityLive && !fo.patient {
		most := max(diskWaitRead, fo.diskWait)
		t := time.NewTimer(most)
		defer t.Stop()
		limit = t.C
		defer func() {
			took := time.Since(began)
			if (most == diskWaitRead || took >= most) && e.disk.noteWait(took, answered, e.diskStep(pf.learnedPartSize())) {
				e.log.Warn("the cache disk answers too slowly for playback: fetching for a while without it")
			}
		}()
	}
	select {
	case seg := <-answer:
		return seg, false, nil
	case <-limit:
	case <-left:
	case <-ctx.Done():
	}
	return nil, true, answer
}

// loadFlight reads a segment from the disk cache or fetches it, whichever is
// there first once the disk is late.
func (e *Engine) loadFlight(ctx context.Context, fl *flight, pf *postedFile, i int, id string, global int, prio core.Priority, fo fetchOpts) (*segData, bool, error) {
	if fo.cacheID == "" || e.cache == nil {
		return e.fetchFlight(ctx, fl, pf, i, id, prio, fo)
	}
	seg, skipped, late := e.storedSegment(ctx, pf, i, global, prio, fo)
	if seg != nil {
		e.cacheHits.Add(1)
		return seg, true, nil
	}
	if !skipped {
		return e.fetchFlight(ctx, fl, pf, i, id, prio, fo)
	}
	if fl != nil {
		fl.maybeStored = true
	}
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	first := make(chan *segData, 1)
	if late != nil {
		go func() {
			select {
			case seg := <-late:
				if seg != nil {
					first <- seg
					cancel()
				}
			case <-fctx.Done():
			}
		}()
	}
	asked := fo
	asked.maybeStored = true
	fetched, fromCache, err := e.fetchFlight(fctx, fl, pf, i, id, prio, asked)
	if err == nil || ctx.Err() != nil {
		return fetched, fromCache, err
	}
	select {
	case seg = <-first:
	default:
		// No provider has it: the disk is what is left, however long it takes.
		seg = e.readStored(ctx, pf, i, global, fo)
	}
	if seg == nil {
		if errors.Is(err, core.ErrArticleMissing) && core.ConclusiveDamage(err) {
			e.noteMissing(pf, id, fo)
		}
		return nil, false, err
	}
	e.cacheHits.Add(1)
	return seg, true, nil
}

// diskPatience is how long a read at off may wait for the disk: what the player has
// ahead of its picture, as far as it told, less what a fetch may need then.
func (s *source) diskPatience(off int64) time.Duration {
	lead, rate := s.playLead.Load(), s.playRate.Load()
	if lead == nil || rate <= 0 || off <= lead.position {
		return 0
	}
	has := time.Duration(float64(off-lead.position)/float64(rate)*float64(time.Second)) - time.Since(time.Unix(0, s.playLeadAt.Load()))
	return min(has-diskSpare, diskWaitMost)
}
