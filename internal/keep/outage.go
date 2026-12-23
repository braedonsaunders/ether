package keep

import "time"

// lossWindow is how long a loss counts for its account's outage rule.
const lossWindow = 24 * time.Hour

// accountReading is what one reading and the stored routes say of an account:
// how many torrents it follows, how many of them are lost to it now or were
// in the last day, and what this reading would write.
type accountReading struct {
	tracked, affected int
	unresolved        bool // a torrent has no answer yet
	proves            bool // the reading can show that nothing is missing
	empty             bool // the account lists nothing at all
	accuses           bool // it would write evidence against a copy
	frozen            bool // the account is frozen already
}

// outage reports so many affected torrents at once that the account is not
// believed: a quarter, and of fewer than ten at least three and half of them.
// One that lists nothing at all is not believed about even one.
func (r accountReading) outage() bool {
	if r.empty {
		return r.affected > 0
	}
	if r.tracked < 10 {
		return r.affected >= 3 && 2*r.affected >= r.tracked
	}
	return 4*r.affected >= r.tracked
}

// accountStep is what follows for the account, and what of the reading may
// be written.
type accountStep struct {
	freeze, thaw bool
	first        bool // a first piece of evidence
	second       bool // the one that decides
}

// step is the one rule for an account's freeze. The first reading with
// evidence against a copy in an outage freezes the account: the provider can
// come back in parts, and what it then still leaves out may be too little to
// look like an outage. A freeze ends with a reading below the threshold that
// leaves nothing open; it wipes all first evidence, so its own is not written
// either.
func (r accountReading) step() accountStep {
	out := r.outage()
	thaw := r.frozen && r.proves && !out && !r.unresolved
	return accountStep{freeze: out && r.accuses && !r.frozen, thaw: thaw, first: !thaw, second: !out && !r.frozen}
}
