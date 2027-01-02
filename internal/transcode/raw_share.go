package transcode

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
)

// Decoded-input queues are the elastic part of the raw lookahead budget.
//
// Whatever fixed depths, guarantees and optional charges leave in the budget
// (the pool) is split fairly between the running continuous outputs: each
// output holds one RawShare, and the decoded-input queues of that output
// (RawElastic) may hold its allowance in pictures beyond their free ones.
// The split is max-min fair: an output whose queues cannot hold its even part
// (small pictures, short queues) gets what they hold, and the others split
// the rest evenly. Allowances are worked out on every picture, so a new
// output immediately lowers every other output's allowance: their producers
// stop decoding ahead until playout has taken them below it. One output can
// never keep another at its minimum depth.
//
// The queues in front of the encoders come first (RawBacklog): each keeps room for one
// second of its pictures, all of them together at most half the budget. Without
// it, the decoders' three seconds took the whole budget, and at 50 pictures a second
// an encoder that was late by 80 ms made its channel repeat pictures.

var rawShares = struct {
	mu       sync.Mutex
	shares   map[*RawShare]struct{}
	backlogs map[*RawBacklog]struct{}
}{shares: map[*RawShare]struct{}{}, backlogs: map[*RawBacklog]struct{}{}}

// rawShareSeconds is one second of raw pictures for every running output and every
// encoder's queue, at their own picture size and frame rate. It raises the budget
// (rawLookaheadLimit) as outputs start and lowers it as they stop.
var rawShareSeconds, rawShareCount atomic.Int64

// RawShare is one continuous output's share of the elastic pool.
type RawShare struct {
	members map[*RawElastic]struct{} // guarded by rawShares.mu
	second  int64                    // one second of this output's pictures

	wakeMu sync.Mutex
	wake   chan struct{} // closed when one of this output's pictures leaves a queue
}

// NewRawShare registers a running continuous output producing format. The
// budget grows by one second of its pictures. Close it when the output stops.
func NewRawShare(format RawFormat) *RawShare {
	s := &RawShare{members: map[*RawElastic]struct{}{}}
	if format.FPSDen > 0 && format.FPSNum > 0 {
		perSecond := int64((format.FPSNum + format.FPSDen - 1) / format.FPSDen)
		s.second = max(0, int64(format.Width)*int64(format.Height)*3/2*perSecond)
	}
	rawShares.mu.Lock()
	rawShares.shares[s] = struct{}{}
	rawShareSeconds.Add(s.second)
	rawShareCount.Add(1)
	rawShares.mu.Unlock()
	rawLookaheadLimit() // log the new limit
	return s
}

// Close removes the output: the remaining outputs split the pool between them.
func (s *RawShare) Close() {
	if s == nil {
		return
	}
	rawShares.mu.Lock()
	if _, running := rawShares.shares[s]; running {
		delete(rawShares.shares, s)
		rawShareSeconds.Add(-s.second)
		rawShareCount.Add(-1)
	}
	rawShares.mu.Unlock()
	rawLookaheadLimit() // log the new limit
	s.notify()
}

// Elastic adds a decoded-picture queue to the output. pictureBytes is one
// picture's full size; free pictures sit outside the budget so the queue can
// always make progress; capacity is the most pictures it can hold; length
// reports how many it holds now.
func (s *RawShare) Elastic(pictureBytes int64, free, capacity int, length func() int) *RawElastic {
	e := &RawElastic{share: s, size: pictureBytes, free: free, capacity: capacity, length: length}
	if s != nil && pictureBytes > 0 {
		rawShares.mu.Lock()
		s.members[e] = struct{}{}
		rawShares.mu.Unlock()
	}
	return e
}

func (s *RawShare) waitChan() <-chan struct{} {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	return s.wake
}

func (s *RawShare) notify() {
	s.wakeMu.Lock()
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
	s.wakeMu.Unlock()
}

// RawElastic is one decoded-picture queue drawing on its output's share.
type RawElastic struct {
	share    *RawShare
	size     int64
	free     int
	capacity int
	length   func() int
}

func (e *RawElastic) heldLocked() int64 {
	return int64(max(0, e.length()-e.free)) * e.size
}

// demandLocked is the most the output's queues can hold beyond their free pictures.
func (s *RawShare) demandLocked() int64 {
	var most int64
	for e := range s.members {
		most += int64(max(0, e.capacity-e.free)) * e.size
	}
	return most
}

// rawAllowancesLocked splits the pool max-min fairly between the outputs.
func rawAllowancesLocked() map[*RawShare]int64 {
	limit := rawLookaheadLimit()
	pool := limit - rawLookaheadBytes.Load()
	for b, room := range rawRoomLocked(limit) {
		pool -= max(0, room-b.used)
	}
	demands := make(map[*RawShare]int64, len(rawShares.shares))
	for s := range rawShares.shares {
		demands[s] = s.demandLocked()
	}
	return splitRaw(max(0, pool), demands)
}

// rawRoomLocked is what each encoder's queue may hold in any case.
func rawRoomLocked(limit int64) map[*RawBacklog]int64 {
	demands := make(map[*RawBacklog]int64, len(rawShares.backlogs))
	for b := range rawShares.backlogs {
		demands[b] = b.second
	}
	return splitRaw(limit/2, demands)
}

// splitRaw gives everyone their demand, or an even part of what the smaller ones leave.
func splitRaw[K comparable](pool int64, demands map[K]int64) map[K]int64 {
	keys := slices.SortedFunc(maps.Keys(demands), func(a, b K) int { return cmp.Compare(demands[a], demands[b]) })
	parts := make(map[K]int64, len(keys))
	for i, k := range keys {
		parts[k] = min(demands[k], pool/int64(len(keys)-i))
		pool -= parts[k]
	}
	return parts
}

// RawBacklog is the queue in front of one encoder.
type RawBacklog struct{ second, used int64 } // guarded by rawShares.mu

// NewRawBacklog gives a queue room for second bytes of pictures. Close it when the
// queue ends.
func NewRawBacklog(second int64) *RawBacklog {
	b := &RawBacklog{second: second}
	rawShares.mu.Lock()
	defer rawShares.mu.Unlock()
	rawShares.backlogs[b] = struct{}{}
	rawShareSeconds.Add(second)
	return b
}

// Try charges one picture. It fits into the queue's own room, or into what nobody has
// a right to. Together with what the decoders' queues hold it stays under the limit.
func (b *RawBacklog) Try(size int64) bool {
	if b == nil {
		b = &RawBacklog{} // no room of its own
	}
	rawShares.mu.Lock()
	defer rawShares.mu.Unlock()
	limit, used := rawLookaheadLimit(), rawLookaheadBytes.Load()
	rooms := rawRoomLocked(limit)
	held, claimed := int64(0), int64(0)
	for s := range rawShares.shares {
		for e := range s.members {
			held += e.heldLocked()
		}
	}
	for o, room := range rooms {
		claimed += max(0, room-o.used)
	}
	for _, a := range rawAllowancesLocked() {
		claimed += a
	}
	if used+held+size > limit || b.used+size > rooms[b] && used+claimed+size > limit {
		return false
	}
	b.used += size
	rawLookaheadBytes.Add(size)
	return true
}

// Release returns the charge of a picture that has left the queue.
func (b *RawBacklog) Release(size int64) {
	if size == 0 {
		return
	}
	rawShares.mu.Lock()
	defer rawShares.mu.Unlock()
	if b != nil {
		b.used -= size
	}
	rawLookaheadBytes.Add(-size)
}

// Close gives the queue's room back.
func (b *RawBacklog) Close() {
	if b == nil {
		return
	}
	rawShares.mu.Lock()
	defer rawShares.mu.Unlock()
	if _, open := rawShares.backlogs[b]; open {
		delete(rawShares.backlogs, b)
		rawShareSeconds.Add(-b.second)
	}
}

// fits reports whether the queue may take one more picture now.
func (e *RawElastic) fits() bool {
	if e.length()+1 <= e.free {
		return true
	}
	rawShares.mu.Lock()
	defer rawShares.mu.Unlock()
	if _, running := rawShares.shares[e.share]; !running {
		// The output stopped; its producers are being cancelled.
		return true
	}
	allowance := rawAllowancesLocked()[e.share]
	var held int64
	for m := range e.share.members {
		held += m.heldLocked()
	}
	return held+e.size <= allowance
}

// Acquire returns once the queue may take one more picture. Call it before
// decoding that picture. It waits for this output's playout to take a picture
// (Consumed), never on a clock.
func (e *RawElastic) Acquire(ctx context.Context) error {
	if e == nil || e.share == nil || e.size <= 0 {
		return ctx.Err()
	}
	for {
		// Take the wake channel before checking, so a picture taken
		// between the check and the wait still wakes this producer.
		wake := e.share.waitChan()
		if e.fits() {
			return nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Consumed reports that a picture left one of this output's queues.
func (e *RawElastic) Consumed() {
	if e != nil && e.share != nil {
		e.share.notify()
	}
}

// Close removes the queue from its output's share.
func (e *RawElastic) Close() {
	if e == nil || e.share == nil {
		return
	}
	rawShares.mu.Lock()
	delete(e.share.members, e)
	rawShares.mu.Unlock()
	e.share.notify()
}
