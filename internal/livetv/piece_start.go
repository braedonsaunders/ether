package livetv

import (
	"sync/atomic"
	"time"
)

// pieceStart is the place in the provider's stream where the first piece begins that a
// copy has not handed out yet.
type pieceStart struct {
	grant *inputGrant
	tap   *upstreamTap
	entry int64
	gap   time.Duration // the longest time without a full picture from there on
	used  atomic.Bool   // a reader of the input has begun there
}

// pieceStartSlack is how far the count of a copy's pieces and the clock of its input may
// be apart at a full picture.
const pieceStartSlack = 500 * time.Millisecond

// nextPiece finds the piece that follows what the copy has handed out, or nil where the
// count does not lead to a full picture: after a jump in the timestamps, or when the
// copy connected again in between.
func (p *relayProducer) nextPiece() *pieceStart { return p.pieceBack(0) }

// pieceBack is the same for the piece that begins back before what the copy has handed
// out.
func (p *relayProducer) pieceBack(back time.Duration) *pieceStart {
	p.mu.Lock()
	startedAt, taken, none := p.startedAt, p.ingest.taken-back, p.ingest.lastMSN < 0 || p.ingest.uncounted
	p.mu.Unlock()
	g := p.s.sessionGrant(p.inputSession())
	if g == nil || none {
		return nil
	}
	g.mu.Lock()
	t := g.tap
	g.mu.Unlock()
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ts == nil {
		return nil
	}
	var rd *tapReader
	for r := range t.active {
		if r.g == g {
			if rd != nil {
				return nil
			}
			rd = r
		}
	}
	if rd == nil || !rd.keyed || rd.began.Sub(startedAt) > 5*time.Second {
		return nil
	}
	at, begin, near := rd.clock+tsTicks(taken), -1, tsTicks(pieceStartSlack)
	for i := len(t.marks) - 1; i >= 0 && t.marks[i].clock >= at-near; i-- {
		m := t.marks[i]
		if d := max(m.clock-at, at-m.clock); m.key && m.entry >= t.ringStartLocked() && d <= near {
			begin, near = i, d
		}
	}
	if begin < 0 {
		return nil
	}
	next, last := &pieceStart{grant: g, tap: t, entry: t.marks[begin].entry}, t.marks[begin].clock
	for _, m := range t.marks[begin+1:] {
		if m.anew {
			return next // the clock says nothing about what follows
		}
		if m.key {
			next.gap, last = max(next.gap, tsTime(m.clock-last)), m.clock
		}
	}
	next.gap = max(next.gap, tsTime(t.headClockLocked()-last))
	return next
}

func tsTime(ticks int64) time.Duration { return time.Duration(ticks) * time.Second / tsClockHz }
func tsTicks(d time.Duration) int64    { return int64(d/time.Millisecond) * tsClockHz / 1000 }

// tooLong reports that no copied segment there can keep to the target. The input often
// has that gap in memory long before the player comes to it.
func (n *pieceStart) tooLong(target time.Duration) bool {
	return n != nil && target > 0 && segmentHLSTarget(n.gap) > target
}

// join lets the next reader of the input begin with this piece.
func (n *pieceStart) join() {
	if n != nil {
		n.grant.joinAt.Store(n)
	}
}

// leave takes that back when the encoder did not start.
func (n *pieceStart) leave() {
	if n != nil {
		n.grant.joinAt.CompareAndSwap(n, nil)
	}
}
