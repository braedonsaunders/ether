package livetv

import (
	"hash/maphash"
	"time"
)

// Some providers start every connection with what they sent during the last half
// minute, on a clock that begins anew each time. The times then say nothing about
// what a viewer has already seen, so the pictures themselves are compared.

const (
	// tsShownPictures is how many committed pictures are remembered: a minute at
	// sixty a second.
	tsShownPictures = 3600
	// tsResentWait is how long a new connection may take to send a picture that is
	// known. What it sends again comes at once, much faster than it plays.
	tsResentWait = time.Second
	// tsResentGap is how long readers without a reserve wait for the end of what is
	// sent again. A longer standstill is worse than some seconds shown twice.
	tsResentGap = 4 * time.Second
	// tsResentFast is how many times as fast as it plays a connection sends what it
	// has saved up. A live picture comes as it plays.
	// Its times tell too, where they are older: then less will do.
	tsResentFast = 3
	tsOlderFast  = 1.5
	// tsResentKeep bounds what is kept while it isn't clear.
	tsResentKeep = (64 << 20) / tsPacket
)

var tsPictureSeed = maphash.MakeSeed()

// tsPicture sums up one picture as the encoder made it. Its times and the way it is
// cut into packets don't count: a provider may write both anew.
type tsPicture struct {
	sum  maphash.Hash
	open bool
}

// add takes a packet of the picture's stream. At the start of the next picture it
// returns the sum of the one before.
func (p *tsPicture) add(pkt []byte) (sum uint64, whole bool) {
	pl := payloadAt(pkt)
	if pl < 0 {
		return 0, false
	}
	if pkt[1]&0x40 != 0 {
		sum, whole = p.finish()
		p.sum.SetSeed(tsPictureSeed)
		p.open = true
		if pl+9 > len(pkt) {
			return sum, whole
		}
		pl = min(pl+9+int(pkt[pl+8]), len(pkt))
	}
	if p.open {
		p.sum.Write(pkt[pl:])
	}
	return sum, whole
}

func (p *tsPicture) finish() (uint64, bool) {
	if !p.open {
		return 0, false
	}
	p.open = false
	return p.sum.Sum64(), true
}

// tsShown are the last committed pictures, oldest first.
type tsShown struct {
	now      tsPicture
	dts      int64 // of the picture being read, as the provider sent it; -1 none
	pictures []tsShownPicture
	full     bool // older ones have been forgotten
	clock    int  // the provider's present clock: one more for each that began anew
}

type tsShownPicture struct {
	sum   uint64
	dts   int64
	clock int
}

// add takes a committed packet of the picture's stream. off is what its times were
// moved by.
func (p *tsShown) add(pkt []byte, off int64) {
	if sum, whole := p.now.add(pkt); whole {
		p.keep(sum)
	}
	if pkt[1]&0x40 != 0 {
		if p.dts = decodeTime(pkt); p.dts >= 0 {
			p.dts = (p.dts - off + tsWrap) % tsWrap
		}
	}
}

func (p *tsShown) finish() {
	if sum, whole := p.now.finish(); whole {
		p.keep(sum)
	}
}

func (p *tsShown) keep(sum uint64) {
	if len(p.pictures) >= 2*tsShownPictures {
		p.pictures = append(p.pictures[:0], p.pictures[len(p.pictures)-tsShownPictures:]...)
		p.full = true
	}
	p.pictures = append(p.pictures, tsShownPicture{sum, p.dts, p.clock})
}

// decodeTime is when the picture or sound that starts in the packet is decoded, -1
// without a time.
func decodeTime(pkt []byte) int64 {
	pts, dts := pesTimes(pkt, payloadAt(pkt))
	if dts >= 0 {
		return readTS(pkt[dts:])
	}
	if pts >= 0 {
		return readTS(pkt[pts:])
	}
	return -1
}

// tsAgain follows a new connection through what it sends again.
type tsAgain struct {
	place    map[uint64]int // where a picture was shown; -1 for one shown more than once
	same     map[tsShownPicture]bool
	pictures []tsShownPicture
	now      tsPicture
	dts      int64 // of the picture being read, as sent
	full     bool  // that is a full picture
	at       int   // the place of the last known picture among those, -1 none yet
	resent   int
	took     time.Duration // since the connection's first bytes, without the provider's pauses
	found    time.Duration // took at the first known picture
	asked    time.Duration // took when a picture was unknown first
	lost     bool          // no picture was known since then
	strange  int           // pictures before the first known one
	older    bool          // by its time, the last one was shown before all that is remembered
	reserve  time.Duration // what the readers had left then
	kept     []tsHeld      // from a full picture on, until it is clear whether it is known
	judged   bool          // a whole picture was compared

	clock     int   // the provider's clock until now
	first     int64 // the oldest picture's time on it, -1 none
	clocked   bool  // known pictures come at their old times: those decide
	goesOn    bool  // that clock goes on
	fresh     bool  // it sends what was not shown before, whatever its times say
	continued bool  // the picture before was the last committed one
	off       int64
}

// before reports a time at most a little before the oldest picture's, on the same
// clock. What the oldest itself shows is compared once it is whole.
func (a *tsAgain) before(dts int64) bool {
	d := (a.first - dts + tsWrap) % tsWrap
	return dts >= 0 && a.first >= 0 && d < tsSameClock
}

func (p *tsShown) again() tsAgain {
	p.finish()
	a := tsAgain{at: -1, dts: -1, first: -1, clock: p.clock, pictures: p.pictures, place: make(map[uint64]int, len(p.pictures)), same: make(map[tsShownPicture]bool, len(p.pictures))}
	for i, pic := range p.pictures {
		if _, twice := a.place[pic.sum]; twice {
			a.place[pic.sum] = -1 // a still image tells nothing about the place
		} else {
			a.place[pic.sum] = i
		}
		a.same[pic] = pic.dts >= 0
		if pic.clock == p.clock && a.first < 0 {
			a.first = pic.dts
		}
	}
	return a
}

// tsJoin tells how a new connection was entered.
type tsJoin struct {
	continued, sameClock bool
	resent, bytes        int
}

type tsVerdict int

const (
	tsMayJoin tsVerdict = iota
	tsHad               // readers have it already
	tsUnsure            // not clear yet: keep it
)

// stuck reports pictures that are kept although nothing has come for a while that
// could tell whether they are known.
func (s *tsSplicer) stuck(now time.Time) bool {
	wait := tsResentWait
	if d := (s.lastOrig - s.again.dts + tsWrap) % tsWrap; s.haveOrig && s.again.dts >= 0 && d < tsSameClock {
		wait = tsResentGap // by its time it was shown before
	}
	return s.seeking && len(s.again.kept) > 0 && now.Sub(s.fedAt) >= wait
}

// release enters with what is kept. See feed for what it returns.
func (s *tsSplicer) release(at int64) ([]byte, []tsMark) {
	s.again.fresh = true
	return s.feed(nil, nil, at)
}

// resent tells what to do with a packet of a new connection that isn't entered yet.
// A picture that is known puts everything up to it behind the readers. An unknown one
// can lie between two that are known: one of them was damaged, or never shown. So from
// the next full picture on, all is kept until a known one comes or none has for a while.
func (s *tsSplicer) resent(pkt []byte, id int, pusi, key bool) tsVerdict {
	a := &s.again
	video := s.videoPID
	if s.pmt == nil && video == tsNoPID {
		video = s.prevVideo
	}
	if len(a.pictures) == 0 || video == tsNoPID || a.clocked || a.fresh || a.continued {
		return tsMayJoin
	}
	known := a.at >= 0 && !a.lost
	// Where pictures may be older than all that is remembered, or differ from it, a
	// later one can still be known. That is worth a short wait.
	search := (a.at >= 0 || s.dedupe && !s.shown.full) && !s.fedAt.IsZero()
	// Before the first known picture that wait is as long as saved-up ones keep coming.
	waits := func(fast float64) bool {
		if a.at >= 0 {
			return a.took-a.asked < tsResentWait
		}
		sent := time.Duration(int64(a.strange)*s.frameDur) * time.Second / tsClockHz
		return a.took < tsResentWait || sent.Seconds() >= fast*a.took.Seconds() && a.took < max(tsResentGap, a.reserve)
	}
	undecided := func() tsVerdict {
		if s.noPicture < tsNoPicture {
			if known || a.older {
				return tsHad // what comes with a known picture
			}
			if len(a.kept) == 0 && !key && a.at < 0 {
				return tsMayJoin // nothing can be entered here
			}
			if len(a.kept) == 0 && !key && search && waits(tsResentFast) {
				return tsHad
			}
			if (key || len(a.kept) > 0) && len(a.kept) < tsResentKeep && (!a.judged || search && waits(tsResentFast)) {
				return tsUnsure
			}
		}
		a.fresh = true
		return tsMayJoin
	}
	if id != video {
		return undecided()
	}
	sum, whole := a.now.add(pkt)
	if !pusi {
		return undecided()
	}
	s.noPicture = 0
	before, full := a.dts, a.full || key
	a.dts, a.full = decodeTime(pkt), key
	if !whole {
		return undecided()
	}
	if a.same[tsShownPicture{sum, before, a.clock}] {
		a.goesOn = true
		if a.clocked = s.dedupe; a.clocked {
			return tsMayJoin
		}
	}
	if ahead := (before - s.lastOrig + tsWrap) % tsWrap; a.at < 0 && before >= 0 && s.haveOrig && id == s.lastVideo && ahead > 0 && ahead < tsSameClock {
		// By its time it comes after all that was shown. A black picture looks like
		// the black one before.
		a.fresh, a.goesOn = true, true
		return tsMayJoin
	}
	at, found := a.at+1, false
	if at > 0 && at < len(a.pictures) {
		found = a.pictures[at].sum == sum
	}
	if !found {
		at, found = a.place[sum]
		found = found && at > a.at
	}
	a.judged = true
	if !found && a.at < 0 {
		a.strange++
	}
	if a.older = !found && a.at < 0 && !s.fedAt.IsZero() && waits(tsOlderFast) && a.before(a.dts); a.older {
		a.kept = nil
		return tsHad
	}
	if !found {
		if !a.lost {
			a.lost, a.asked = true, a.took
		}
		known = false
		return undecided()
	}
	a.at, a.lost, a.kept = at, false, nil
	if a.resent++; a.resent == 1 {
		a.found = a.took
	}
	if at == len(a.pictures)-1 && (a.resent > 1 || full) && !s.loose && before >= 0 && s.haveOrig && id == s.lastVideo {
		// This picture comes after the last committed one. It needs no full
		// picture before it, and the times go on from there.
		a.continued = true
		a.off = (s.lastOrig + s.lastVideoOff - before + 2*tsWrap) % tsWrap
		return tsMayJoin
	}
	// At this speed the rest takes that long.
	took := a.took - a.found
	rest := took * time.Duration(len(a.pictures)-1-at) / time.Duration(a.resent)
	if took >= tsResentWait && a.took+rest > max(tsResentGap, a.reserve) {
		a.fresh = true
		return tsMayJoin
	}
	return tsHad
}
