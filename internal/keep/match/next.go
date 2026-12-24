package match

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// state is what may be done with a candidate now.
type state int

const (
	canGo  state = iota
	notNow       // not taken now
	spent        // never by this job
)

// choice is a candidate as next sees it.
type choice struct {
	state state
	until time.Time // when one that is not taken now may be; zero: not known
}

// next is the candidate to take now, the best that can go, -1 for none. again is
// the earliest time one of the others may be taken.
func next(all []choice) (take int, again time.Time) {
	take = -1
	for i, c := range all {
		if c.state == canGo && take < 0 {
			take = i
		}
		if c.state == notNow && !c.until.IsZero() {
			again = sooner(again, c.until)
		}
	}
	return take, again
}

// choices is what j may do with each candidate, after what this step has
// learned (w). eligible: it has any release at all that Keep could take.
func (p *pass) choices(j keep.Job, candidates []core.Release, w *walk, now time.Time) (all []choice, eligible bool) {
	all = make([]choice, len(candidates))
	for i, rel := range candidates {
		c := &all[i]
		c.state = notNow
		if rel.Protocol != core.ProtocolTorrent || !torrentHash(rel.TorrentInfoHash()) {
			continue
		}
		eligible = true
		hash := rel.TorrentInfoHash()
		if !p.marked.Allows(hash, "") || p.wrong[hash] {
			c.state = spent // never added and never waited for: match has noted it (keep.WrongFile)
			continue
		}
		held := keep.HeldUntil(j.Attempts, rel.ID, hash, now)
		learned, known := w.learned[i]
		switch {
		case !held.IsZero():
			c.until = held
		case known:
			c.until = learned
		case keep.Spent(j.Attempts, rel.ID, hash):
			c.state = spent
		case j.Adds >= keep.MaxAdds:
			if j.CountsAnew() {
				c.until = w.rooms.soon // zero: never
			}
		case !w.rooms.none.IsZero():
			c.until = w.rooms.none
		default:
			c.state = canGo
		}
	}
	return all, eligible
}
