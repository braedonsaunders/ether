package keep

import (
	"fmt"
	"testing"
)

// TestFailedSlowFirstCopy: the first of a torrent's other copies uses up the
// time of every reading that asks it. The others have their turn all the same,
// and are asked for the file before the title is given up.
func TestFailedSlowFirstCopy(t *testing.T) {
	for _, n := range []int{2, 3} {
		for _, last := range []CopyFact{CopyHas, CopyLacks} {
			t.Run(fmt.Sprintf("%d copies, the last says %d", n, last), func(t *testing.T) {
				w, _ := newListWorld(t)
				k, h := w.readyFilm(1, "p", "a")
				items := map[string]ListedCopy{"item1": {h.ContentKey, RouteFailed}}
				for i := range n {
					items[fmt.Sprint("new", i)] = ListedCopy{h.ContentKey, RoutePresent}
				}
				asked, over, turns := map[string]int{}, false, 0
				for reading := 1; reading <= 8; reading++ {
					l := whole(items)
					l.Place = map[string]int{"new0": 0, "new1": 1, "new2": 2}
					over = false
					l.Over = func() bool { return over }
					l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
						if over {
							t.Errorf("reading %d asked %s after its end", reading, id)
						}
						switch asked[id]++; id {
						case "new0":
							over = true
							turns++
							return nil
						case fmt.Sprint("new", n-1):
							return []CopyFact{last}
						}
						return []CopyFact{CopyLacks}
					}
					w.next(l)
					w.restart()
					want := "ready"
					if last == CopyLacks && reading >= 5 { // the slow one was asked in the first reading, and a day later
						want = "needs-you/failed-on-account"
					}
					if got := w.state(k); got != want {
						t.Errorf("reading %d: %s, want %s, asked %v", reading, got, want, asked)
					}
				}
				for i := range n {
					if asked[fmt.Sprint("new", i)] == 0 {
						t.Errorf("new%d was never asked", i)
					}
				}
				if last == CopyLacks && turns < 2 {
					t.Errorf("given up after %d turns of the slow copy", turns)
				}
			})
		}
	}
}

// TestFailedNoAnswerInOutage: what a reading leaves open in an outage is
// forgotten when the freeze ends, as a first failure is, whether the account
// was frozen before or by that reading.
func TestFailedNoAnswerInOutage(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		for _, asks := range []bool{true, false} { // the copy does not answer, or the list leaves it open
			t.Run(fmt.Sprintf("frozen=%v, a copy asked=%v", frozen, asks), func(t *testing.T) {
				w, _ := newListWorld(t)
				var keeps []Keep
				good := map[string]ListedCopy{}
				for i := 1; i <= 5; i++ {
					k, h := w.readyFilm(i, "p", "a")
					keeps = append(keeps, k)
					good[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RoutePresent}
				}
				hash := good["item1"].Hash
				read := func(beside, outage bool) string {
					items := map[string]ListedCopy{}
					for id, item := range good {
						if id < "item3" || !outage || frozen {
							items[id] = item
						}
					}
					items["item1"] = ListedCopy{hash, RouteFailed}
					if beside {
						items["new"] = ListedCopy{hash, map[bool]RouteStatus{true: RoutePresent}[asks]}
					}
					l := whole(items)
					l.CopyFacts = func(string, string, []BoundFile) []CopyFact { return []CopyFact{CopyUnknown} }
					w.next(l)
					return w.state(keeps[0])
				}
				if outage := read(false, false); outage != "ready" {
					t.Fatal(outage)
				}
				if frozen {
					must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
				}
				read(true, true)
				for reading := 1; reading <= 6; reading++ {
					want, day := "ready", 6 // the first only ended the freeze
					if frozen {
						day = 5 // the reading before it did
					}
					if reading >= day {
						want = "needs-you/failed-on-account" // a day after the first that counts
					}
					if got := read(true, false); got != want {
						t.Errorf("reading %d after it: %s, want %s", reading, got, want)
					}
				}
			})
		}
	}
}

// TestFrozenAccountTurns: though no reading of a frozen account counts, the
// copies it asks go to the end of the line. Else the same ones that never have
// the file would be asked for ever, and the one that has it never.
func TestFrozenAccountTurns(t *testing.T) {
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(maxMissingChecks + 1)
	w.confirmed("1=1")
	last := len(keeps)
	for range 2 {
		must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1) ON CONFLICT DO NOTHING`))
		l := whole(items)
		l.CopyFacts = func(_, hash string, _ []BoundFile) []CopyFact {
			if hash == hashOf(last) {
				return []CopyFact{CopyHas}
			}
			return []CopyFact{CopyLacks}
		}
		w.next(l)
	}
	if got := w.state(keeps[last-1]); got != "ready" {
		t.Error(got)
	}
}

// TestFailedAgain: the two turns after which a title is given up are both in
// the present failure of its copy. The ones of an earlier failure count for
// nothing, also when this one has not come to the other item yet, and also
// after a restart.
func TestFailedAgain(t *testing.T) {
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(1)
	bad := items["item1"]
	read := func(from, to int, status RouteStatus, asks bool, want string) {
		t.Helper()
		for reading := from; reading <= to; reading++ {
			items["item1"] = ListedCopy{bad.Hash, status}
			l := whole(items)
			l.Over = func() bool { return !asks }
			l.CopyFacts = func(string, string, []BoundFile) []CopyFact { return nil }
			w.next(l)
			w.restart()
			if got := w.state(keeps[0]); got != want {
				t.Errorf("reading %d: %s, want %s", reading, got, want)
			}
		}
	}
	const ready, failed = "ready", "needs-you/failed-on-account"
	read(1, 4, RouteFailed, true, ready)
	read(5, 5, RouteFailed, true, failed)
	read(6, 6, RoutePresent, true, ready)
	read(7, 12, RouteFailed, false, ready)
	read(13, 16, RouteFailed, true, ready)
	read(17, 17, RouteFailed, true, failed)
}

// TestFailedAllReached: however long a sweep over all of the account's copies
// takes, the last one has its turn.
func TestFailedAllReached(t *testing.T) {
	const n = 500
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(n)
	w.confirmed("1=1")
	last := keeps[n-1]
	for range (n + maxMissingChecks - 1) / maxMissingChecks {
		l := whole(items)
		l.CopyFacts = func(_, hash string, _ []BoundFile) []CopyFact {
			if hash == hashOf(n) {
				return []CopyFact{CopyHas}
			}
			return []CopyFact{CopyLacks}
		}
		w.next(l)
		w.restart()
	}
	if got := w.state(last); got != "ready" {
		t.Errorf("the last one is %s", got)
	}
}

// TestCopyTurnGoes: a turn is stored for as long as its item can be asked,
// however long ago it was.
func TestCopyTurnGoes(t *testing.T) {
	absent := func(l *Listing, _ string) { delete(l.Items, "new01") }
	cut := func(l *Listing, _ string) { absent(l, ""); l.Whole, l.CanMiss = false, false }
	for _, tc := range []struct {
		name   string
		days   int // since it was asked
		change func(*Listing, string)
		want   int
	}{
		{"nothing changes", 40, func(*Listing, string) {}, 1},
		{"the recorded copy moves", 40, func(l *Listing, hash string) { l.Items["item1"] = ListedCopy{hash, RoutePending} }, 1},
		{"the item is not in a list with an end missing", 29, cut, 1},
		{"nor for a month", 31, cut, 0},
		{"the item is not in a whole list", 1, absent, 0},
		{"the recorded copy is good again", 1, func(l *Listing, hash string) { l.Items["item1"] = ListedCopy{hash, RoutePresent} }, 0},
		{"the clock went back", -1, func(*Listing, string) {}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			_, items := w.oldFailures(1)
			for reading := range 3 {
				l := whole(items)
				l.CopyFacts = func(string, string, []BoundFile) []CopyFact { return []CopyFact{CopyUnknown} }
				if reading > 0 { // not asked again
					l.Over = func() bool { return true }
					tc.change(&l, hashOf(1))
				}
				w.next(l)
				if reading == 0 {
					must(w.db.ExecContext(t.Context(), `UPDATE keep_copy_turns SET asked_at=?`, ms(w.clock.db.AddDate(0, 0, -tc.days))))
				}
			}
			var n int
			check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_copy_turns`).Scan(&n))
			if n != tc.want {
				t.Errorf("%d turns, want %d", n, tc.want)
			}
		})
	}
}

// TestCopyTurnsInOutage: a list that lacks much of the account for once takes
// no turn away. Else the same items would be the first again after each such
// reading, and the last one never have its turn.
func TestCopyTurnsInOutage(t *testing.T) {
	const n = maxMissingChecks + 1
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(n)
	w.confirmed("1=1")
	good := map[string]ListedCopy{}
	for i := n + 1; i <= n+10; i++ {
		_, h := w.readyFilm(i, "p", "a")
		good[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RoutePresent}
	}
	for range 2 {
		short, all := whole(items), whole(items)
		for id, item := range items {
			if item.Status == RoutePresent {
				delete(short.Items, id)
			}
		}
		for id, item := range good {
			all.Items[id] = item
		}
		all.CopyFacts = func(_, hash string, _ []BoundFile) []CopyFact {
			if hash == hashOf(n) {
				return []CopyFact{CopyHas}
			}
			return []CopyFact{CopyLacks}
		}
		short.CopyFacts = all.CopyFacts
		w.next(all)
		w.next(short)
	}
	if got := w.state(keeps[n-1]); got != "ready" {
		t.Error(got)
	}
}

// TestThawClearsOpenTurns: the reading that ends a freeze clears what was left
// open before it, also of the items it asked itself.
func TestThawClearsOpenTurns(t *testing.T) {
	w, _ := newListWorld(t)
	_, items := w.oldFailures(1)
	for range 2 {
		l := whole(items)
		l.CopyFacts = func(string, string, []BoundFile) []CopyFact { return []CopyFact{CopyUnknown} }
		w.next(l)
		var open bool
		check(t, w.db.QueryRowContext(t.Context(), `SELECT open_at>0 FROM keep_copy_turns`).Scan(&open))
		if frozen := frozenAccount(t, w.s); frozen {
			t.Fatal("still frozen")
		}
		var thawed bool
		check(t, w.db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM keep_routes WHERE first_failed_at IS NULL)`).Scan(&thawed))
		if open == thawed {
			t.Errorf("open %v, thawed %v", open, thawed)
		}
		must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
	}
}

// TestRefusedReading: once the account refuses a question, the reading counts
// for nothing, also not for a missing item that a whole list proves gone. The
// items it asked before that go to the end of the line, or the ones after them
// would never have their turn.
func TestRefusedReading(t *testing.T) {
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(8)
	missing, h := w.readyFilm(9, "p", "a")
	w.healthy(10, 40, items)
	asked, answers := map[string]bool{}, 0
	read := func(refuses bool) {
		l, refused := whole(items), false
		answers = 0
		l.StillAnswered = func() bool { return !refused }
		l.Over = func() bool { return refused }
		l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
			if refuses && answers == 2 {
				refused = true
				return NotAsked
			}
			answers++
			asked[id] = true
			return []CopyFact{CopyLacks}
		}
		w.next(l)
	}
	for range 4 {
		read(true)
	}
	if len(asked) != 8 {
		t.Errorf("%d of 8 items were asked in four refused readings", len(asked))
	}
	read(false)
	read(true)
	if got := w.states(h); got != "item9:present/1" {
		t.Errorf("the missing copy after a refused reading: %s", got)
	}
	for _, k := range append(keeps, missing) {
		if got := w.state(k); got != "ready" {
			t.Errorf("title %d after a refused reading: %s", k.ID, got)
		}
	}
	read(false)
	if got := w.states(h); got != "item9:gone/2" {
		t.Errorf("the missing copy after two whole readings: %s", got)
	}
	if got := w.state(keeps[0]); got != "needs-you/failed-on-account" {
		t.Errorf("the failed copy after two whole readings: %s", got)
	}
}
