package runner

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// rulesQuiet is how long nobody may have edited the settings of a search or the profile of a title
// before stopped titles are searched for by them: somebody who edits a profile saves more than once.
const rulesQuiet = time.Minute

// rulesState is what a term knows of the stopped titles whose rules are others: that there can be
// some, and when nobody edits them any more. Which they are the database says (keep/rules.go).
type rulesState struct {
	look  bool             // they are to be compared: the term begins, or something changed
	some  bool             // the comparison found some, and not all had their turn
	quiet time.Time        // when the edits are over, by the local clock; zero before the first comparison
	today *keep.RulesToday // the ones that this turn goes by, nil until it asks
}

// next is when a turn that ends now goes on with them: again at once, in so long, or not at all,
// which is only so if nothing is to be compared and nobody waits. older: a server of an older version
// is up.
func (st *rulesState) next(now time.Time, older bool) (again bool, in time.Duration) {
	left := st.quiet.Sub(now)
	switch {
	case !st.look && !st.some:
		return false, 0
	case left > 0:
		return false, left
	case older:
		return false, keep.KnownRetry
	}
	return true, 0
}

// rulesEdited has the leader compare the rules of the stopped titles once the edits are over.
func (r Runner) rulesEdited() {
	if r.Reconcile != nil {
		r.Reconcile.rules.Store(true)
	}
}

// hearRules takes up what changed since: an edit, a server that came or left, which may be an older
// one, and a title that stopped when its rules had changed already.
func (w worker) hearRules(now time.Time) {
	st := w.rules
	if w.rec.rules.Swap(false) {
		st.look, st.quiet = true, now.Add(rulesQuiet)
	}
	if w.rec.members.Swap(false) || w.store.StoppedLate() {
		st.look = true
	}
}

// rulesToday are the rules that this turn goes by. They are asked for once.
func (w worker) rulesToday(ctx context.Context) (keep.RulesToday, error) {
	if w.rules == nil {
		return w.store.RulesToday(ctx)
	}
	if w.rules.today == nil {
		today, err := w.store.RulesToday(ctx)
		if err != nil {
			return keep.RulesToday{}, err
		}
		w.rules.today = &today
	}
	return *w.rules.today, nil
}

// lookAtRules compares the rules of the stopped titles: when a term begins, a minute after the last
// edit, so that hundreds of titles that get another profile one after the other are one change, and
// after what else hearRules takes up. A term that begins and finds some waits for that minute as
// well, for the last edit can be a moment ago. While an older server is up nothing is compared.
func (w worker) lookAtRules(ctx context.Context) error {
	st := w.rules
	if st == nil || w.rec == nil || w.walks == nil {
		return nil
	}
	now := w.seams.clock()
	st.today = nil
	if w.hearRules(now); !st.look || st.quiet.After(now) {
		return nil
	}
	today, err := w.rulesToday(ctx)
	if err != nil || !today.Known {
		return err
	}
	w.seams.note("rules")
	some, err := w.store.OtherRules(ctx, today)
	if err != nil {
		return err
	}
	if st.look, st.some = false, some; !some {
		*w.tries = 0 // what more tries left to an edit that was taken back goes on (keep.Store.FollowTries)
	}
	if st.quiet.IsZero() {
		if st.quiet = now; some {
			st.quiet = now.Add(rulesQuiet)
		}
	}
	return nil
}

// rulesTurn begins the search of the next of them, unless there was an edit since the turn began.
// again asks for another turn at once, and in says in how long there is something to do, zero for
// nothing (rulesState.next).
func (w worker) rulesTurn(ctx context.Context) (begun int, again bool, in time.Duration, err error) {
	st := w.rules
	if st == nil || w.rec == nil || w.walks == nil {
		return 0, false, 0, nil
	}
	now := w.seams.clock()
	w.hearRules(now)
	if again, in = st.next(now, st.today != nil && !st.today.Known); !again || st.look {
		return 0, again, in, nil
	}
	today, err := w.rulesToday(ctx)
	if err != nil {
		return 0, false, 0, err
	}
	begun, more, at, err := w.walks.SearchChanged(ctx, today)
	if err != nil {
		return begun, false, 0, err
	}
	if !more {
		st.some, *w.tries = false, 0 // as lookAtRules
	}
	if at.IsZero() {
		return begun, true, 0, nil
	}
	db, err := w.store.DatabaseTime(ctx)
	return begun, false, max(at.Sub(db), time.Millisecond), err
}
