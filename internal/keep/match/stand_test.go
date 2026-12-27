package match

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// The rule for every set of three ways to stand, for a search, a pick and a season:
// whoever may take the release later keeps it from being spent or left, and each wait has
// an end or an account that is read again. So also for what TestOrderOfTheAccounts does
// not have: an add that is stopped for another title, an unfinished item, and an account
// that has the torrent and says so before a send.
func TestDecide(t *testing.T) {
	now := executionTime
	ends := map[stand]time.Duration{saidNoToIt: keep.ExcludedFor, hasIt: 5 * time.Hour, keptOut: 50 * time.Hour, unfinished: keep.HeldFor, stoppedIt: keep.HeldFor,
		isFull: 2 * time.Hour, roomSoon: 10 * time.Minute, isPaused: 30 * time.Hour, holdsIt: 4 * time.Hour}
	// Waited for, and without a known end: for six hours after a no.
	cannot := []stand{isUnread, stoppedIt, unfinished, isPaused, holdsIt}
	for n := range stands * stands * stands {
		of := []accountStand{{is: n % stands}, {is: n / stands % stands}, {is: n / stands / stands}}
		if slices.ContainsFunc(of, func(s accountStand) bool { return s.is == isFree }) {
			continue // it is asked before this is a question
		}
		has := func(any ...stand) bool {
			return slices.ContainsFunc(of, func(s accountStand) bool { return slices.Contains(any, s.is) })
		}
		q := asker{now: now}
		for i := range of {
			if d := ends[of[i].is]; d != 0 {
				of[i].until = now.Add(d)
			}
			if (of[i].is == isFull || of[i].is == roomSoon) && (q.room.IsZero() || of[i].until.Before(q.room)) {
				q.room = of[i].until
			}
		}
		answered, full := has(saidNoToIt, hasIt, noAddLeft), has(isFull, roomSoon)
		for _, others := range []time.Duration{0, 3 * time.Hour, -time.Hour} { // no answer that counts, one not long ago, and one long ago
			if q.others = now.Add(others); others == 0 {
				q.others = time.Time{}
			}
			over := others < 0
			for kind := range 4 {
				q.picked, q.season, q.spent = kind == 1, kind == 2, kind == 3
				if q.picked && has(keptOut, unfinished) {
					continue // it passes what other jobs met, or does not ask there again
				}
				v := decide(tallied(of), q)
				name := fmt.Sprint(of[0].is, of[1].is, of[2].is, " others ", others, " kind ", kind, " fate ", v.fate, " after ", v.until.Sub(now))
				timed := !v.until.IsZero()
				if timed && !v.until.After(now) {
					t.Errorf("%s: a time that is over", name)
				}
				switch v.fate {
				case goesOn:
					if !timed && !v.unread || q.picked && v.by != stoppedIt {
						t.Errorf("%s: goes on, and nothing ends that", name)
					}
				case rests, passedOver, waitsPause:
					if !timed || v.fate == rests && !q.season {
						t.Errorf("%s: no time", name)
					}
				case nothing, isSpent, pickFails:
					if full || has(keptOut) || has(hasIt) || has(cannot...) && !(over && answered && !q.picked && !q.season) {
						t.Errorf("%s: an account may take it later", name)
					}
				}
				if answered && !q.picked && !q.season && (v.fate == waitsRead || v.fate == waitsPause || v.fate == passedOver) {
					t.Errorf("%s: the job waits, and not the release", name)
				}
				if q.season && answered && !full && v.fate != rests {
					t.Errorf("%s: the season holds its place", name)
				}
				if q.spent && answered && has(cannot...) && !over && others > 0 && timed && v.until.After(q.others) {
					t.Errorf("%s: more than six hours", name)
				}
			}
		}
	}

	// Whose turn it is, by the order: a free one first, and before any answer the first
	// that is paused or has room soon.
	for _, tc := range []struct {
		of       []stand
		answered bool // another release of the job
		want     int
	}{
		{[]stand{isPaused, isFree, isFree}, false, 0},
		{[]stand{isPaused, isFree, isFree}, true, 1},
		{[]stand{refusesIt, roomSoon, isFree}, false, 1},
		{[]stand{isFree, isPaused, isFree}, false, 0},
		{[]stand{isPaused, saidNoToIt, isFree}, false, 2},
		{[]stand{roomSoon, hasIt, isFree}, false, 2},
		{[]stand{isPaused, isFull, isFull}, true, -1},
		{[]stand{isFull, isUnread, keptOut}, false, -1},
	} {
		var of []accountStand
		for _, is := range tc.of {
			of = append(of, accountStand{is: is})
		}
		if got := whoseTurn(of, tc.answered); got != tc.want {
			t.Errorf("%v, answered %t: %d, want %d", tc.of, tc.answered, got, tc.want)
		}
	}
}
