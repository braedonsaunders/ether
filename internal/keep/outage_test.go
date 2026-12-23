package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// setOf is the set an account is frozen with, as the list shows it.
func setOf(t *testing.T, s *Store, fp string) string {
	t.Helper()
	return waiting(t, s, fp).id
}

func waiting(t *testing.T, s *Store, fp string) frozenSet {
	t.Helper()
	var at int64
	check(t, s.db.QueryRowContext(t.Context(), `SELECT frozen_at FROM keep_account_freezes WHERE account_fp=?`, fp).Scan(&at))
	return must(s.frozenSet(t.Context(), fp, at, must(s.DatabaseTime(t.Context())), must(s.applied(t.Context(), "keep", failedAtStep))))
}

// The rule itself: what follows from the counts and from what a reading can
// say.
func TestAccountStep(t *testing.T) {
	const (
		freeze = 1 << iota
		thaw
		first
		second
	)
	for _, tc := range []struct {
		name string
		in   accountReading
		want int
	}{
		{"all well", accountReading{tracked: 20, answers: true}, first | second},
		{"below a quarter", accountReading{tracked: 40, affected: 9, answers: true, accuses: true}, first | second},
		{"a quarter, nothing new against a copy", accountReading{tracked: 40, affected: 10, answers: true}, first},
		{"a quarter", accountReading{tracked: 40, affected: 10, answers: true, accuses: true}, first | freeze},
		{"two of a small account", accountReading{tracked: 3, affected: 2, answers: true, accuses: true}, first | second},
		{"three of a small account", accountReading{tracked: 6, affected: 3, answers: true, accuses: true}, first | freeze},
		{"less than half of a small account", accountReading{tracked: 7, affected: 3, answers: true, accuses: true}, first | second},
		{"nothing tracked", accountReading{answers: true}, first | second},
		{"lists nothing at all, one of many missing", accountReading{tracked: 40, affected: 1, answers: true, accuses: true, empty: true}, first | freeze},
		{"lists nothing at all, nothing is missed", accountReading{tracked: 40, answers: true, empty: true, frozen: true}, thaw},
		{"frozen, still an outage", accountReading{tracked: 40, affected: 10, answers: true, accuses: true, frozen: true}, first},
		{"frozen, below it", accountReading{tracked: 40, affected: 9, answers: true, accuses: true, frozen: true}, thaw},
		{"frozen, below it with one open", accountReading{tracked: 40, affected: 1, answers: true, accuses: true, unresolved: true, frozen: true}, first},
		{"frozen, a reading that was cut", accountReading{tracked: 40, frozen: true}, first},
		{"one open", accountReading{tracked: 40, affected: 2, answers: true, accuses: true, unresolved: true}, first | second},
	} {
		got := tc.in.step()
		bits := 0
		for i, on := range []bool{got.freeze, got.thaw, got.first, got.second} {
			if on {
				bits |= 1 << i
			}
		}
		if bits != tc.want {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

// What one stored copy and a reading say of its torrent. The reading ends at
// 100 hours, a loss counts for 24 of them.
func TestCopyWeight(t *testing.T) {
	const h = int64(time.Hour / time.Millisecond)
	at := func(hour int64) sql.NullInt64 { return sql.NullInt64{Int64: hour * h, Valid: true} }
	good, failed, gone := readRoute{status: RoutePresent}, readRoute{status: RouteFailed, firstFailed: at(70)}, readRoute{status: RouteGone}
	with := func(r readRoute, set func(*readRoute)) readRoute { set(&r); return r }
	failedAt := func(r readRoute, hour int64) readRoute { return with(r, func(r *readRoute) { r.failedAt = at(hour) }) }
	goneAt := func(r readRoute, hour int64) readRoute { return with(r, func(r *readRoute) { r.gone = at(hour) }) }
	cleaned := with(goneAt(failedAt(failed, 74), 99), func(r *readRoute) { r.status = RouteGone })
	const none = RouteGone // not listed
	tracked, missing, broken := copyWeight{tracked: true}, copyWeight{tracked: true, missing: true}, copyWeight{tracked: true, failed: true}
	for _, tc := range []struct {
		name   string
		r      readRoute
		listed RouteStatus
		newer  bool
		want   copyWeight
	}{
		{"finished", good, RoutePresent, false, tracked},
		{"on its way", good, RoutePending, false, tracked},
		{"unknown", good, "", false, tracked},
		{"missing", good, none, false, missing},
		{"failed", good, RouteFailed, false, broken},
		{"missing, bound since", good, none, true, tracked},
		{"failed, bound since", good, RouteFailed, true, tracked},
		{"lost today", goneAt(gone, 76), none, false, missing},
		{"lost before", goneAt(gone, 75), none, false, copyWeight{}},
		{"lost today, back", goneAt(gone, 76), RoutePresent, false, tracked},
		{"lost today, back and failed", goneAt(gone, 76), RouteFailed, false, broken},
		{"lost before, back and failed", goneAt(gone, 75), RouteFailed, false, copyWeight{}},
		{"failed today", failedAt(failed, 76), RouteFailed, false, broken},
		{"failed today, removed", failedAt(failed, 76), none, false, broken},
		{"failed today, on its way", failedAt(failed, 76), RoutePending, false, tracked},
		{"failed before", failedAt(failed, 75), RouteFailed, false, copyWeight{}},
		{"failed before, removed", failedAt(failed, 75), none, false, copyWeight{}},
		{"failed before, gone today", cleaned, none, false, copyWeight{}},
		{"failed, nobody knows when", failed, RouteFailed, false, copyWeight{}},
		{"failed again on an older server", with(failedAt(failed, 80), func(r *readRoute) { r.seenAt = 90 * h; r.firstFailed = at(91) }), RouteFailed, false, copyWeight{}},
	} {
		tc.r.id, tc.r.hash = "1", "abc"
		l := whole(map[string]ListedCopy{"1": {"abc", tc.listed}})
		if tc.listed == none {
			delete(l.Items, "1")
		}
		if got := tc.r.weight(l, fromMS(100*h), tc.newer); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// outageStep is one reading of an account or one answer of its owner.
type outageStep struct {
	// do is a reading: the copies in order, as in "3! 9+". + finished,
	// ! failed, - gone, ~ gone and no answer by id, ? unknown. A word before
	// it says which kind: "cut" was refused, "id" proves absence by id only,
	// "list" proves none, "part" neither and leaves something out. "later" is
	// 30 hours after the last instead of 6. "confirm" confirms the set shown
	// now, "stale" the one before the last reading, which is refused.
	do   string
	want string // the account and its copies after it: "frozen", present, failed, gone
}

// Whole accounts through a provider's bad day.
func TestOutages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		copies int
		twice  string // the copies the account's second entry has too: a range "1-3"
		steps  []outageStep
	}{
		{"everything failed at once", 12, "", []outageStep{
			{"12!", "frozen 12 0 0"}, {"12!", "frozen 12 0 0"}, {"12!", "frozen 12 0 0"}, {"12+", "12 0 0"}, {"1! 11+", "12 0 0"}, {"1! 11+", "11 1 0"}}},
		{"everything failed, small account", 3, "", []outageStep{{"3!", "frozen 3 0 0"}, {"3!", "frozen 3 0 0"}, {"3+", "3 0 0"}}},
		{"two failures in a small account", 3, "", []outageStep{{"2! 1+", "3 0 0"}, {"2! 1+", "1 2 0"}}},
		{"below a quarter", 13, "", []outageStep{{"3! 10+", "13 0 0"}, {"3! 10+", "10 3 0"}}},
		{"missing and failed mixed", 12, "", []outageStep{
			{"1- 2! 9+", "frozen 12 0 0"}, {"1- 2! 9+", "frozen 12 0 0"}, {"confirm", "9 2 1"}}},
		{"one after the other within a day", 12, "", []outageStep{
			{"1! 11+", "12 0 0"}, {"1! 11+", "11 1 0"}, {"1! 1- 10+", "11 1 0"}, {"1! 1- 10+", "10 1 1"}, {"1! 1- 1! 9+", "frozen 10 1 1"}, {"1! 1- 1! 9+", "frozen 10 1 1"}}},
		{"one after the other over days", 12, "", []outageStep{
			{"1! 11+", "12 0 0"}, {"1! 11+", "11 1 0"}, {"later 1! 1- 10+", "11 1 0"}, {"1! 1- 10+", "10 1 1"}, {"later 1! 1- 1! 9+", "10 1 1"}, {"1! 1- 1! 9+", "9 2 1"}}},
		{"ninety old failures and ten good copies that go", 100, "", []outageStep{
			{"90! 10+", "frozen 100 0 0"}, {"90! 10+", "frozen 100 0 0"}, {"confirm", "10 90 0"},
			{"later 90! 10+", "10 90 0"}, {"90! 10-", "frozen 10 90 0"}, {"90! 10-", "frozen 10 90 0"}, {"90- 10-", "frozen 10 90 0"}, {"90- 10+", "10 90 0"}, {"90- 10+", "10 90 0"}, {"90- 10+", "10 0 90"}}},
		{"ninety old failures and ten good copies that fail", 100, "", []outageStep{
			{"90! 10+", "frozen 100 0 0"}, {"90! 10+", "frozen 100 0 0"}, {"confirm", "10 90 0"},
			{"later 100!", "frozen 10 90 0"}, {"100!", "frozen 10 90 0"}}},
		{"failed ones removed on the day", 40, "", []outageStep{
			{"9! 31+", "40 0 0"}, {"9! 31+", "31 9 0"}, {"9- 31+", "31 9 0"}, {"9- 31+", "31 0 9"}}},
		{"first reading only", 12, "", []outageStep{{"12!", "frozen 12 0 0"}, {"12+", "12 0 0"}, {"12!", "frozen 12 0 0"}, {"12!", "frozen 12 0 0"}}},
		{"a cut reading", 12, "", []outageStep{
			{"cut 12!", "12 0 0"}, {"12!", "frozen 12 0 0"}, {"cut 12!", "frozen 12 0 0"}, {"12!", "frozen 12 0 0"}, {"cut 12-", "frozen 12 0 0"}, {"cut 3! 9+", "frozen 12 0 0"}}},
		{"partial recovery", 12, "", []outageStep{
			{"12!", "frozen 12 0 0"}, {"12!", "frozen 12 0 0"}, {"3! 9+", "frozen 12 0 0"}, {"2! 1? 9+", "frozen 12 0 0"}, {"2! 10+", "12 0 0"}, {"2! 10+", "12 0 0"}, {"2! 10+", "10 2 0"}}},
		{"the set changed: one is back", 12, "", []outageStep{
			{"6! 6+", "frozen 12 0 0"}, {"6! 6+", "frozen 12 0 0"}, {"1+ 5! 6+", "frozen 12 0 0"}, {"stale", "frozen 12 0 0"}, {"confirm", "7 5 0"}}},
		{"the set changed: one more", 12, "", []outageStep{
			{"6! 6+", "frozen 12 0 0"}, {"6! 6+", "frozen 12 0 0"}, {"6! 1- 5+", "frozen 12 0 0"}, {"stale", "frozen 12 0 0"}, {"confirm", "5 6 1"}}},
		{"the set changed: one is gone instead", 12, "", []outageStep{
			{"6! 6+", "frozen 12 0 0"}, {"6! 6+", "frozen 12 0 0"}, {"5! 1- 6+", "frozen 12 0 0"}, {"stale", "frozen 12 0 0"}, {"confirm", "6 5 1"}}},
		{"two names, the good ones on both", 12, "4-12", []outageStep{{"3! 9+", "frozen 12 0 0"}, {"3! 9+", "frozen 12 0 0"}, {"confirm", "9 3 0"}}},
		{"two names, the failed ones on both", 9, "1-2", []outageStep{{"2! 7+", "9 0 0"}, {"2! 7+", "7 2 0"}}},
		{"no list of it proves absence", 12, "", []outageStep{
			{"list 12!", "frozen 12 0 0"}, {"list 12!", "frozen 12 0 0"}, {"list 1- 11+", "frozen 12 0 0"}, {"list 12+", "12 0 0"}}},
		{"no list of it is whole", 12, "", []outageStep{
			{"part 12!", "frozen 12 0 0"}, {"part 12!", "frozen 12 0 0"}, {"part 12!", "frozen 12 0 0"}, {"part 12!", "frozen 12 0 0"}, {"part 12!", "frozen 12 0 0"}, {"part 1- 11+", "frozen 12 0 0"}, {"part 12+", "12 0 0"}}},
		{"seventeen without an answer in one reading", 100, "", []outageStep{
			{"id 30- 70+", "frozen 100 0 0"}, {"id 30- 70+", "frozen 100 0 0"}, {"id 17- 83+", "100 0 0"},
			{"id 17- 83+", "100 0 0"}, {"id 17- 83+", "85 0 15"}, {"id 17- 83+", "83 0 17"}}},
		{"seventeen, one without an answer for long", 100, "", []outageStep{
			{"id 1~ 29- 70+", "frozen 100 0 0"}, {"id 1~ 29- 70+", "frozen 100 0 0"}, {"id 1~ 16- 83+", "frozen 100 0 0"}, {"id 1~ 16- 83+", "frozen 100 0 0"}, {"id 17- 83+", "100 0 0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			w.account("p", "cred", "a")
			w.account("q", "cred-q", "a")
			var from, to int
			fmt.Sscanf(tc.twice, "%d-%d", &from, &to)
			var hashes []string
			for i := 1; i <= tc.copies; i++ {
				_, h := w.readyFilm(i, "p", "a")
				hashes = append(hashes, h.ContentKey)
				if i >= from && i <= to {
					check(t, w.s.PutRoute(t.Context(), Route{HoldID: h.ID, ProviderID: "q", AccountFP: "a", ItemID: fmt.Sprint("item", i), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
				}
			}
			owner := Principal{ID: 1, Owner: true}
			before := ""
			for n, step := range tc.steps {
				switch step.do {
				case "stale":
					if err := (Service{Store: w.s}).ConfirmAccountLoss(t.Context(), owner, "a", before); !errors.Is(err, ErrStale) {
						t.Fatalf("step %d: %v", n+1, err)
					}
				case "confirm":
					check(t, (Service{Store: w.s}).ConfirmAccountLoss(t.Context(), owner, "a", setOf(t, w.s, "a")))
					check(t, newListWorker().read(t.Context(), w.s))
				default:
					if frozenAccount(t, w.s) {
						before = setOf(t, w.s, "a")
					}
					w.outageReading(step.do, hashes)
				}
				if got := w.copies(); got != step.want {
					t.Fatalf("step %d, %s: %s, want %s", n+1, step.do, got, step.want)
				}
			}
			w.exact("at the end")
		})
	}
}

func (w *readyWorld) outageReading(do string, hashes []string) {
	w.t.Helper()
	l, silent := whole(nil), map[string]bool{}
	i := 0
	for _, word := range strings.Fields(do) {
		var n int
		var state rune
		if _, err := fmt.Sscanf(word, "%d%c", &n, &state); err != nil {
			switch word {
			case "cut":
				l.CanMiss, l.Answered, l.Whole = false, false, false
			case "list":
				l.CanMiss = false
			case "part":
				l.CanMiss, l.Whole = false, false
			case "id":
				l.CanMiss = false
				l.CheckMissing = func(id, _ string) RouteStatus {
					if silent[id] {
						return ""
					}
					return RouteGone
				}
			case "later":
				w.clock.db = w.clock.db.Add(24 * time.Hour)
			default:
				w.t.Fatal(do, err)
			}
			continue
		}
		for range n {
			id := fmt.Sprint("item", i+1)
			switch state {
			case '+', '!', '?':
				l.Items[id] = ListedCopy{hashes[i], map[rune]RouteStatus{'+': RoutePresent, '!': RouteFailed}[state]}
			case '~':
				silent[id] = true
			}
			i++
		}
	}
	if i != len(hashes) {
		w.t.Fatalf("%s lists %d of %d copies", do, i, len(hashes))
	}
	w.next(l)
}

// copies is the account and its torrents: present, failed and gone. Both
// entries of a copy must say the same.
func (w *readyWorld) copies() string {
	w.t.Helper()
	var n [3]int
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(DISTINCT CASE WHEN status='present' THEN hold_id END),COUNT(DISTINCT CASE WHEN status='failed' THEN hold_id END),COUNT(DISTINCT CASE WHEN status='gone' THEN hold_id END) FROM keep_routes`).Scan(&n[0], &n[1], &n[2]))
	out := fmt.Sprintf("%d %d %d", n[0], n[1], n[2])
	if frozenAccount(w.t, w.s) {
		out = "frozen " + out
	}
	return out
}

// The list says of a frozen account how many torrents are missing and how
// many failed, and names the set. A copy seen by other work changes it; so
// does nothing else. A loss told by the owner says which it was.
func TestFrozenSet(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	w.account("p", "cred", "a")
	var hashes []string
	for i := 1; i <= 6; i++ {
		_, h := w.readyFilm(i, "p", "a")
		hashes = append(hashes, h.ContentKey)
	}
	w.outageReading("1- 3! 2+", hashes)
	w.outageReading("1- 3! 2+", hashes)
	shown := func() FrozenAccount {
		t.Helper()
		all := must(w.s.frozenAccounts(ctx, map[string]string{"p": "cred"}))
		if len(all) != 1 {
			t.Fatal(all)
		}
		return all[0]
	}
	was := shown()
	if was.Missing != 1 || was.Failed != 3 || was.Set == "" {
		t.Fatalf("%+v", was)
	}
	w.outageReading("1- 3! 2+", hashes)
	if now := shown(); now != was {
		t.Errorf("the same reading again: %+v, was %+v", now, was)
	}
	good := whole(map[string]ListedCopy{"item2": {hashes[1], RoutePresent}})
	check(t, w.s.RecordSightings(ctx, "p", "a", must(w.s.DatabaseTime(ctx)), good))
	now := shown()
	if now.Missing != 1 || now.Failed != 2 || now.Set == was.Set {
		t.Errorf("one was seen: %+v, was %+v", now, was)
	}
	if err := (Service{Store: w.s}).ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", was.Set); !errors.Is(err, ErrStale) {
		t.Error(err)
	}
	if got := w.copies(); got != "frozen 6 0 0" {
		t.Error("after a stale confirmation:", got)
	}
	check(t, (Service{Store: w.s}).ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", now.Set))
	if got := w.copies(); got != "3 2 1" {
		t.Error("after the confirmation:", got)
	}
	for i, want := range []string{"lost", "", "lost failed", "lost failed", "", ""} {
		told := []string{"kept owner"}
		if want != "" {
			told = append(told, want)
		}
		wantSaid(t, w.s, core.MovieKey(int64(i+1)), told...)
	}
}

// Only a scheduled reading freezes an account or ends a freeze.
func TestSightingsLeaveFreeze(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	good, bad := whole(nil), whole(nil)
	for i := 1; i <= 4; i++ {
		_, h := w.readyFilm(i, "p", "a")
		good.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RoutePresent}
		bad.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RouteFailed}
	}
	w.clock.db = w.clock.db.Add(accountInterval)
	check(t, w.s.RecordSightings(ctx, "p", "a", w.clock.db, bad))
	if frozenAccount(t, w.s) {
		t.Fatal("a sighting froze the account")
	}
	w.next(bad)
	if !frozenAccount(t, w.s) {
		t.Fatal("not frozen")
	}
	w.clock.db = w.clock.db.Add(time.Minute)
	check(t, w.s.RecordSightings(ctx, "p", "a", w.clock.db, good))
	if !frozenAccount(t, w.s) {
		t.Fatal("a sighting ended the freeze")
	}
	w.next(good)
	if frozenAccount(t, w.s) {
		t.Fatal("still frozen")
	}
}

// A reading that may end a freeze and the owner's confirmation wait for each
// other at keep_account_reads, before either has the freeze or a copy, also
// where the reading proves no absence.
func TestReadingBesideConfirmation(t *testing.T) {
	ctx := t.Context()
	w := newLockWorld(t)
	w.account("p", "cred", "a")
	var hashes []string
	for i := 1; i <= 4; i++ {
		_, h := w.readyFilm(i, "p", "a")
		hashes = append(hashes, h.ContentKey)
	}
	w.outageReading("4!", hashes)
	w.outageReading("4!", hashes)
	set := setOf(t, w.s, "a")
	good := whole(nil)
	good.CanMiss = false
	for i, hash := range hashes {
		good.Items[fmt.Sprint("item", i+1)] = ListedCopy{hash, RoutePresent}
	}
	w.clock.db = w.clock.db.Add(accountInterval)
	a := must(w.s.StartRead(ctx, "p", "a"))
	read := func(ctx context.Context, s *Store) error { return s.CompleteRead(ctx, a, good) }
	confirm := func(ctx context.Context, s *Store) error {
		return Service{Store: s}.ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", set)
	}
	if store.DialectOf(w.db) != store.Postgres {
		check(t, read(ctx, w.s)) // SQLite serializes writers
		if err := confirm(ctx, w.s); !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
		return
	}
	blocker := must(w.db.BeginTx(ctx, nil))
	defer blocker.Rollback()
	must(blocker.ExecContext(ctx, `SELECT 1 FROM keep_account_reads FOR UPDATE`))
	first := w.waits(1, read)
	second := w.waits(2, confirm)
	for _, table := range []string{"keep_account_freezes", "keep_holds", "keep_routes"} {
		if _, err := blocker.ExecContext(ctx, `SELECT 1 FROM `+table+` FOR UPDATE NOWAIT`); err != nil {
			t.Fatalf("a row of %s is taken: %v", table, err)
		}
	}
	check(t, blocker.Rollback())
	check(t, <-first)
	if err := <-second; !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if got := w.copies(); got != "4 0 0" {
		t.Error(got)
	}
}
