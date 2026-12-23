package keep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// When a failed copy was confirmed as failed. One from before has no time:
	// it failed long ago.
	store.Register("keep", failedAtStep, `ALTER TABLE keep_routes ADD COLUMN failed_at BIGINT;`)
}

// failedAtStep is the keep version that dates a failure. Before it no copy is
// judged failed: many at once could not be told from old ones.
const failedAtStep = 37

// lossWindow is how long a loss or a failure counts for its account's outage
// rule. An older one, and a failure without a time, is on neither side of it.
const lossWindow = 24 * time.Hour

// accountReading is what one reading and the stored routes say of an account.
// A torrent counts once, however many copies or provider entries the account
// has of it. It is affected when no usable copy covers its files: its
// copy is missing or listed as failed now, or was found so in lossWindow.
type accountReading struct {
	tracked, affected int
	unresolved        bool // the reading has no answer about a tracked torrent
	answers           bool // it has the authority to say that a copy is lost or failed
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

// accountStep is what follows for the account, and what the reading may
// write. Good news it may always write.
type accountStep struct {
	freeze, thaw bool
	first        bool // first evidence: a first miss or failure, and what is open
	second       bool // what decides: a loss or a failure
}

// step is the one rule for an account's freeze. The first reading with
// evidence against a copy in an outage freezes the account: the provider can
// come back in parts, and what it then still leaves out may be too little to
// look like an outage. A freeze ends with a reading below the threshold that
// leaves nothing open. That wipes all first evidence, so its own is not
// written either.
func (r accountReading) step() accountStep {
	out := r.outage()
	thaw := r.frozen && r.answers && !out && !r.unresolved
	return accountStep{freeze: out && r.accuses && !r.frozen, thaw: thaw, first: !thaw, second: !out && !r.frozen}
}

// lost reports a copy that is stored as gone or failed, and whether that was
// found in lossWindow. A failed one that is gone since counts from its
// failure: whoever cleans it up loses nothing new.
func (r readRoute) lost(now time.Time) (lost, recent bool) {
	at := r.gone
	switch {
	case r.known():
		if at = r.failedAt; at.Int64 <= r.seenAt {
			return true, false // an older server's failure, after a sighting it wrote
		}
	case r.status != RouteGone:
		return false, false
	}
	return true, at.Valid && at.Int64 >= ms(now.Add(-lossWindow))
}

// copyWeight is what stored copies and a reading say of one torrent for the
// outage rule. Of copies the reading is too old for, only what is stored
// counts.
type copyWeight struct{ tracked, missing, failed bool }

func (r readRoute) weight(l Listing, now time.Time, newer bool) (w copyWeight) {
	lost, recent := r.lost(now)
	if lost && !recent {
		return w
	}
	w.tracked = true
	item := l.Items[r.id]
	here := item.Hash == r.hash && !newer
	switch {
	case here && item.Status == RouteFailed && l.Answered, lost && !here && r.known():
		w.failed = true
	case lost && !here, !lost && !here && !newer && l.CanMiss:
		w.missing = true
	}
	return w
}

// weigh counts the account's torrents, and the affected ones among them.
func (a ReadStart) weigh(routes []readRoute, l Listing, now time.Time, holds map[int64]*readHold) (tracked, affected int) {
	torrents := map[int64]copyWeight{}
	for _, r := range routes {
		w, all := r.weight(l, now, a.newer(r, now)), torrents[r.hold]
		torrents[r.hold] = copyWeight{all.tracked || w.tracked || r.listed(l), all.missing || w.missing, all.failed || w.failed}
	}
	for id, w := range torrents {
		if !w.tracked {
			continue
		}
		tracked++
		// holds has each torrent whose recorded copies are not all finished.
		// A missing copy says less than a failed one: a second item that is
		// there but not finished, or that says nothing, can still have it.
		if h := holds[id]; h != nil && h.verdict != copyHeld && (w.failed || w.missing && h.verdict != copyUnsaid && !h.there) {
			affected++
		}
	}
	return tracked, affected
}

// undecided is the first evidence on a copy, which nothing has decided yet, and
// what it would become. A thaw wipes it and the owner's confirmation makes it
// final.
func (r readRoute) undecided(now time.Time) (RouteStatus, int64) {
	switch {
	case r.status != RouteGone && r.first.Valid:
		return RouteGone, r.first.Int64
	case r.status == RoutePresent && r.failing(now):
		return RouteFailed, r.firstFailed.Int64
	}
	return "", 0
}

// frozenSet is what a frozen account waits with: its copies with first
// evidence, those that would be gone and those that would be failed. id
// changes with the freeze, the copies, and what is said of each since when.
type frozenSet struct {
	missing, failed []readRoute
	id              string
}

// torrents counts the set by torrent, one with both as missing.
func (f frozenSet) torrents() (missing, failed int) {
	seen := map[int64]bool{}
	for _, r := range f.missing {
		seen[r.hold] = true
	}
	missing = len(seen)
	for _, r := range f.failed {
		seen[r.hold] = true
	}
	return missing, len(seen) - missing
}

// evidenceRoutes is the condition for the routes with first evidence.
func evidenceRoutes(failures bool) string {
	if !failures {
		return missingRoutes
	}
	return "account_fp=? AND next_due>0 AND status IN ('present','failed') AND (first_miss_at IS NOT NULL OR first_failed_at IS NOT NULL)"
}

func frozenSetSQL(failures bool) string {
	return `SELECT provider_id,hold_id,item_id,'',` + routeEvidence(failures) + ` FROM keep_routes WHERE ` + evidenceRoutes(failures) + ` ORDER BY hold_id,provider_id,item_id`
}

// frozenSet reads the set of an account frozen at a time.
func (s *Store) frozenSet(ctx context.Context, fp string, at int64, now time.Time, failures bool) (out frozenSet, err error) {
	rows, err := s.db.QueryContext(ctx, frozenSetSQL(failures), fp)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	sum := sha256.New()
	fmt.Fprintln(sum, at)
	for rows.Next() {
		r, err := scanReadRoute(rows)
		if err != nil {
			return out, err
		}
		cause, since := r.undecided(now)
		switch cause {
		case RouteGone:
			out.missing = append(out.missing, r)
		case RouteFailed:
			out.failed = append(out.failed, r)
		default:
			continue
		}
		fmt.Fprintf(sum, "%d %q %q %s %d\n", r.hold, r.provider, r.id, cause, since)
	}
	out.id = hex.EncodeToString(sum.Sum(nil)[:8])
	return out, rows.Err()
}
