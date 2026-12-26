package stream

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// How many reads beside the player's take stored articles from the cache disk at
// once. A hard disk moves its head for each of them, so more would only stand in
// front of the player. A fast disk is done with each in a moment.
const (
	diskTracks = 4 // a subtitle track somebody has chosen and waits for
	diskAside  = 2 // seek pictures, markers, checks
)

type diskReader int

const (
	diskPlayer diskReader = iota
	diskTrack
	diskOther
)

// diskTurns lets a player's read of stored articles go before a subtitle
// track's, and both before those of other work on the same disk.
type diskTurns struct {
	places [diskOther + 1]chan struct{}

	mu    sync.Mutex
	under map[chan struct{}]diskReader // reads under way that others wait for
}

func newDiskTurns() *diskTurns {
	return &diskTurns{
		places: [...]chan struct{}{diskTrack: make(chan struct{}, diskTracks), diskOther: make(chan struct{}, diskAside)},
		under:  map[chan struct{}]diskReader{},
	}
}

// take waits for a place, and then for the reads under way that go before this
// one. It doesn't wait for those that begin meanwhile: a client that takes all it
// can get would never let it through.
func (d *diskTurns) take(ctx context.Context, who diskReader) (done func(), err error) {
	ended := make(chan struct{})
	place := d.places[who]
	if place != nil {
		select {
		case place <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	d.mu.Lock()
	var before []chan struct{}
	for other, reader := range d.under {
		if reader < who {
			before = append(before, other)
		}
	}
	if who != diskOther {
		d.under[ended] = who
	}
	d.mu.Unlock()
	done = func() {
		d.mu.Lock()
		delete(d.under, ended)
		d.mu.Unlock()
		close(ended)
		if place != nil {
			<-place
		}
	}
	for _, other := range before {
		select {
		case <-other:
		case <-ctx.Done():
			done()
			return nil, ctx.Err()
		}
	}
	return done, nil
}

// diskTurn takes the read's turn at the cache disk. A read that needs nothing
// from there has none, nor has one that needs something from outside as well: it
// would keep its place while a provider doesn't answer. Work beside
// playback waits here, before it shares an article's fetch: a player that wants
// the same article must not join one that waits.
func (s *source) diskTurn(ctx context.Context, off, n int64, prio core.Priority) (done func(), err error) {
	who := diskPlayer
	switch {
	case core.IsSubtitleTrackRead(ctx) && prio != core.PriorityPrefetch:
		who = diskTrack
	case prio == core.PriorityPrefetch, core.IsBackgroundCheck(ctx):
		who = diskOther
	case prio != core.PriorityLive:
		return func() {}, nil // the player's own read-ahead
	}
	if !s.stored(off, n) {
		return func() {}, nil
	}
	return s.e.diskTurns.take(ctx, who)
}

// listedCache tells from its index alone, without the disk, what is stored.
type listedCache interface {
	Listed(releaseID string, segment int) bool
}

// stored reports whether [off, off+n) comes from the disk, as far as the cache's
// index knows: every article that isn't in memory is there, and at least one is.
// That includes the headers that a volume's place has to be confirmed with.
func (s *source) stored(off, n int64) bool {
	index, ok := s.e.cache.(listedCache)
	if !ok || s.fo.cacheID == "" || s.plan.layout() == nil {
		return false
	}
	found := false
	here := func(pf *postedFile, i int) bool {
		slot := pf.cacheSlot(i)
		if s.e.hot.has(segKey{s.rel.digest, slot}) {
			return true
		}
		if !index.Listed(s.fo.cacheID, slot) {
			return false
		}
		found = true
		return true
	}
	for _, pc := range s.plan.fetchPieces(off, n) {
		from, to, gap := s.plan.unconfirmed(pc.vol)
		if gap {
			return false
		}
		for ; from < to; from++ {
			if !here(s.plan.vols[from], 0) {
				return false
			}
		}
		pf := s.plan.vols[pc.vol]
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			if !here(pf, i) {
				return false
			}
		}
	}
	return found
}
