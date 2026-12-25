package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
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

// ConfirmAccountLoss confirms by the account itself, for tests without a
// configured provider.
func (s Service) ConfirmAccountLoss(ctx context.Context, p Principal, fp, set string) error {
	return s.confirmLoss(ctx, p, set, func(*Store) (string, error) { return fp, nil })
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
		{"frozen, a reading that was cut", accountReading{tracked: 40, frozen: true}, first},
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
	missed := with(good, func(r *readRoute) { r.first = at(90) })
	failing := with(good, func(r *readRoute) { r.firstFailed = at(90) })
	both, nothing := copyWeight{true, true, true}, copyWeight{}
	for _, tc := range []struct {
		name    string
		r       readRoute
		listed  RouteStatus
		newer   bool // the copy is newer than the reading
		noProof bool // the list proves no absence
		want    copyWeight
	}{
		{"finished", good, RoutePresent, false, false, tracked},
		{"on its way", good, RoutePending, false, false, tracked},
		{"unknown", good, "", false, false, tracked},
		{"missing", good, none, false, false, missing},
		{"missing from a list that proves nothing", good, none, false, true, nothing},
		{"failed", good, RouteFailed, false, false, broken},
		{"missing, bound since", good, none, true, false, nothing},
		{"failed, bound since", good, RouteFailed, true, false, nothing},
		{"missed before, finished", missed, RoutePresent, false, false, tracked},
		{"missed before, on its way", missed, RoutePending, false, false, missing},
		{"missed before, not in a list that proves nothing", missed, none, false, true, missing},
		{"failing before, unknown", failing, "", false, false, broken},
		{"failing before, not in a list that proves nothing", failing, none, false, true, broken},
		{"lost today", goneAt(gone, 76), none, false, false, missing},
		{"lost before", goneAt(gone, 75), none, false, false, nothing},
		{"lost today, back", goneAt(gone, 76), RoutePresent, false, false, tracked},
		{"lost before, back", goneAt(gone, 75), RoutePresent, false, false, tracked},
		{"lost today, on its way", goneAt(gone, 76), RoutePending, false, false, missing},
		{"lost today, back and failed", goneAt(gone, 76), RouteFailed, false, false, both},
		{"lost before, back and failed", goneAt(gone, 75), RouteFailed, false, false, nothing},
		{"failed today", failedAt(failed, 76), RouteFailed, false, false, broken},
		{"failed today, removed", failedAt(failed, 76), none, false, false, broken},
		{"failed today, on its way", failedAt(failed, 76), RoutePending, false, false, broken},
		{"failed before", failedAt(failed, 75), RouteFailed, false, false, nothing},
		{"failed before, removed", failedAt(failed, 75), none, false, false, nothing},
		{"failed before, gone today", cleaned, none, false, false, nothing},
		{"failed, nobody knows when", failed, RouteFailed, false, false, nothing},
		{"failed again on an older server", with(failedAt(failed, 80), func(r *readRoute) { r.seenAt = 90 * h; r.firstFailed = at(91) }), RouteFailed, false, false, nothing},
	} {
		tc.r.id, tc.r.hash = "1", "abc"
		l := whole(map[string]ListedCopy{"1": {"abc", tc.listed}})
		l.CanMiss = !tc.noProof
		if tc.listed == none {
			delete(l.Items, "1")
		}
		if got := tc.r.weight(l, fromMS(100*h), 76*h, tc.newer); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// outageStep is one reading of an account or one answer of its owner.
type outageStep struct {
	// do is a reading: the copies in order, as in "3! 9+". + finished,
	// ! failed, - gone, ~ gone and no answer by id, ? unknown, > on its way.
	// h and l are failed and m is gone, each beside a finished item under
	// another id, which has the file (h) or lacks it (l, m). A word before
	// it says which kind: "cut" was refused, "id" proves absence by id only,
	// "list" proves none, "part" neither and leaves something out. "later" is
	// 30 hours after the last instead of 6. "confirm" confirms the set shown
	// now, "stale" the one before the last reading, which is refused.
	do string
	// want is the account and its torrents after it, in order: present, failed
	// and gone, with more letters where its copies differ.
	want string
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
			{"12!", "frozen 12p"}, {"12!", "frozen 12p"}, {"12!", "frozen 12p"}, {"12+", "12p"}, {"1! 11+", "12p"}, {"1! 11+", "1f 11p"}}},
		{"everything failed, small account", 3, "", []outageStep{{"3!", "frozen 3p"}, {"3!", "frozen 3p"}, {"3+", "3p"}}},
		{"two failures in a small account", 3, "", []outageStep{{"2! 1+", "3p"}, {"2! 1+", "2f 1p"}}},
		{"below a quarter", 13, "", []outageStep{{"3! 10+", "13p"}, {"3! 10+", "3f 10p"}}},
		{"missing and failed mixed", 12, "", []outageStep{
			{"1- 2! 9+", "frozen 12p"}, {"1- 2! 9+", "frozen 12p"}, {"confirm", "1g 2f 9p"}}},
		{"one after the other within a day", 12, "", []outageStep{
			{"1! 11+", "12p"}, {"1! 11+", "1f 11p"}, {"1! 1- 10+", "1f 11p"}, {"1! 1- 10+", "1f 1g 10p"}, {"1! 1- 1! 9+", "frozen 1f 1g 10p"}, {"1! 1- 1! 9+", "frozen 1f 1g 10p"}}},
		{"one after the other over days", 12, "", []outageStep{
			{"1! 11+", "12p"}, {"1! 11+", "1f 11p"}, {"later 1! 1- 10+", "1f 11p"}, {"1! 1- 10+", "1f 1g 10p"}, {"later 1! 1- 1! 9+", "1f 1g 10p"}, {"1! 1- 1! 9+", "1f 1g 1f 9p"}}},
		{"failed today and on its way again", 12, "", []outageStep{
			{"2! 10+", "12p"}, {"2! 10+", "2f 10p"}, {"1> 1? 1! 9+", "frozen 2f 10p"}, {"1> 1? 1! 9+", "frozen 2f 10p"}}},
		{"ninety old failures and ten good copies that go", 100, "", []outageStep{
			{"90! 10+", "frozen 100p"}, {"90! 10+", "frozen 100p"}, {"confirm", "90f 10p"},
			{"90! 10+", "90f 10p"}, {"90! 10-", "frozen 90f 10p"}, {"90! 10-", "frozen 90f 10p"}, {"90- 10-", "frozen 90f 10p"}, {"90- 10+", "90f 10p"}, {"90- 10+", "90f 10p"}, {"90- 10+", "90g 10p"}}},
		{"ninety old failures and ten good copies that fail", 100, "", []outageStep{
			{"90! 10+", "frozen 100p"}, {"90! 10+", "frozen 100p"}, {"confirm", "90f 10p"}, {"100!", "frozen 90f 10p"}, {"100!", "frozen 90f 10p"}}},
		{"failed ones removed on the day", 40, "", []outageStep{
			{"9! 31+", "40p"}, {"9! 31+", "9f 31p"}, {"9- 31+", "9f 31p"}, {"9- 31+", "9g 31p"}}},
		{"first reading only", 12, "", []outageStep{{"12!", "frozen 12p"}, {"12+", "12p"}, {"12!", "frozen 12p"}, {"12!", "frozen 12p"}}},
		{"a cut reading", 12, "", []outageStep{
			{"cut 12!", "12p"}, {"12!", "frozen 12p"}, {"cut 12!", "frozen 12p"}, {"12!", "frozen 12p"}, {"cut 12-", "frozen 12p"}, {"cut 3! 9+", "frozen 12p"}}},
		{"partial recovery", 12, "", []outageStep{
			{"12!", "frozen 12p"}, {"12!", "frozen 12p"}, {"3! 9+", "frozen 12p"}, {"2! 1? 9+", "frozen 12p"}, {"2> 1? 9+", "frozen 12p"}, {"3? 9+", "frozen 12p"}, {"2! 10+", "12p"}, {"2! 10+", "12p"}, {"2! 10+", "2f 10p"}}},
		{"three days and nothing comes back", 40, "", []outageStep{
			{"9! 31+", "40p"}, {"9! 31+", "9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"}, {"14! 26+", "frozen 9f 31p"},
			{"confirm", "14f 26p"}, {"15! 25+", "14f 26p"}, {"15! 25+", "15f 25p"}}},
		{"the set changed: one is back", 12, "", []outageStep{
			{"6! 6+", "frozen 12p"}, {"6! 6+", "frozen 12p"}, {"1+ 5! 6+", "frozen 12p"}, {"stale", "frozen 12p"}, {"confirm", "1p 5f 6p"}}},
		{"the set changed: one more", 12, "", []outageStep{
			{"6! 6+", "frozen 12p"}, {"6! 6+", "frozen 12p"}, {"6! 1- 5+", "frozen 12p"}, {"stale", "frozen 12p"}, {"confirm", "6f 1g 5p"}}},
		{"the set changed: one is gone instead", 12, "", []outageStep{
			{"6! 6+", "frozen 12p"}, {"6! 6+", "frozen 12p"}, {"5! 1- 6+", "frozen 12p"}, {"stale", "frozen 12p"}, {"confirm", "5f 1g 6p"}}},
		{"two names, the good ones on both", 12, "4-12", []outageStep{{"3! 9+", "frozen 12p"}, {"3! 9+", "frozen 12p"}, {"confirm", "3f 9p"}}},
		{"two names, the failed ones on both", 9, "1-2", []outageStep{{"2! 7+", "9p"}, {"2! 7+", "2f 7p"}}},
		{"no list of it proves absence", 12, "", []outageStep{
			{"list 12!", "frozen 12p"}, {"list 12!", "frozen 12p"}, {"list 12-", "frozen 12p"}, {"list 3- 9+", "frozen 12p"}, {"list 1- 11+", "12p"}}},
		{"one it never lists again", 12, "", []outageStep{
			{"list 1- 11+", "12p"}, {"list 1- 11!", "frozen 12p"}, {"list 1- 11!", "frozen 12p"}, {"list 1- 11+", "12p"}}},
		{"no list of it is whole", 12, "", []outageStep{
			{"part 12!", "frozen 12p"}, {"part 12!", "frozen 12p"}, {"part 12!", "frozen 12p"}, {"part 12!", "frozen 12p"}, {"part 12!", "frozen 12p"}, {"part 12+", "12p"}}},
		{"a list that ends early, all of it failed", 100, "", []outageStep{
			{"part 20! 80-", "frozen 100p"}, {"part 20! 80-", "frozen 100p"}, {"part 20! 80-", "frozen 100p"}, {"part 20! 80-", "frozen 100p"}, {"part 20! 80-", "frozen 100p"}}},
		{"seventeen without an answer in one reading", 100, "", []outageStep{
			{"id 30- 70+", "frozen 100p"}, {"id 30- 70+", "frozen 100p"}, {"id 17- 83+", "100p"}}},
		{"thirty that never have an answer", 100, "", []outageStep{
			{"id 4- 26~ 70+", "frozen 100p"}, {"id 4- 26~ 70+", "frozen 100p"}, {"id 4- 26~ 70+", "frozen 100p"}, {"id 1- 20~ 79+", "100p"}}},
		{"duplicates that have the files", 40, "", []outageStep{
			{"40h", "40p"}, {"40h", "32fp 8p"}, {"40h", "40fp"}, {"40h", "40fp"}}},
		{"duplicates that lack them", 40, "", []outageStep{{"40l", "frozen 40p"}, {"40l", "frozen 40p"}, {"40l", "frozen 40p"}, {"9l 31+", "40p"}}},
		{"seventeen missing beside duplicates that lack them", 100, "", []outageStep{
			{"id 30m 70+", "frozen 100p"}, {"id 30m 70+", "frozen 100p"}, {"id 17m 83+", "100p"}}},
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
	l, silent, has := whole(nil), map[string]bool{}, map[string]bool{}
	l.CopyFacts = func(id, _ string, bound []BoundFile) []CopyFact {
		fact := CopyLacks
		if has[id] {
			fact = CopyHas
		}
		return slices.Repeat([]CopyFact{fact}, len(bound))
	}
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
			case '+', '!', '?', '>', 'h', 'l':
				l.Items[id] = ListedCopy{hashes[i], map[rune]RouteStatus{'+': RoutePresent, '!': RouteFailed, 'h': RouteFailed, 'l': RouteFailed, '>': RoutePending}[state]}
			case '~':
				silent[id] = true
			}
			if strings.ContainsRune("hlm", state) {
				dup := fmt.Sprint("dup", i+1)
				l.Items[dup], has[dup] = ListedCopy{hashes[i], RoutePresent}, state == 'h'
			}
			i++
		}
	}
	if i != len(hashes) {
		w.t.Fatalf("%s lists %d of %d copies", do, i, len(hashes))
	}
	w.next(l)
}

// copies is the account and its torrents, as outageStep.want says them.
func (w *readyWorld) copies() string {
	w.t.Helper()
	of := map[int64]string{}
	check(w.t, w.s.each(w.t.Context(), `SELECT DISTINCT hold_id,status FROM keep_routes ORDER BY hold_id,status`, func(rows *sql.Rows) error {
		var hold int64
		var status string
		err := rows.Scan(&hold, &status)
		of[hold] += status[:1]
		return err
	}))
	var out []string
	if frozenAccount(w.t, w.s) {
		out = append(out, "frozen")
	}
	last, n := "", 0
	for _, hold := range slices.Sorted(maps.Keys(of)) {
		if of[hold] != last && n > 0 {
			out, n = append(out, fmt.Sprint(n, last)), 0
		}
		last = of[hold]
		n++
	}
	return strings.Join(append(out, fmt.Sprint(n, last)), " ")
}

// The list says of a frozen account how many torrents are missing and how
// many failed, one with both in both, and names the set. One that another copy
// covers is not in it. A copy seen by other work changes it; so does nothing
// else. A loss told by the owner says which it was.
func TestFrozenSet(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	w.account("p", "cred", "a")
	var hashes []string
	for i := 1; i <= 6; i++ {
		_, h := w.readyFilm(i, "p", "a")
		hashes = append(hashes, h.ContentKey)
		if i == 1 || i == 5 {
			check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("other", i), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
		}
	}
	list := func() Listing {
		l := whole(map[string]ListedCopy{"other1": {hashes[0], RouteFailed}, "other5": {hashes[4], RoutePresent}})
		for i, status := range map[int]RouteStatus{2: RouteFailed, 3: RouteFailed, 4: RoutePresent, 5: RouteFailed, 6: RoutePresent} {
			l.Items[fmt.Sprint("item", i)] = ListedCopy{hashes[i-1], status}
		}
		return l
	}
	w.next(list())
	w.next(list())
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
	w.next(list())
	if now := shown(); now != was {
		t.Errorf("the same reading again: %+v, was %+v", now, was)
	}
	good := whole(map[string]ListedCopy{"item2": {hashes[1], RoutePresent}})
	check(t, w.s.RecordSightings(ctx, "p", "a", must(w.s.DatabaseTime(ctx)), good))
	now := shown()
	if now.Missing != 1 || now.Failed != 2 || now.Set == was.Set {
		t.Errorf("one was seen: %+v, was %+v", now, was)
	}
	owner := Principal{ID: 1, Owner: true}
	with := func(configured map[string]string) Service {
		return Service{Store: w.s, Configured: func() map[string]string { return configured }}
	}
	svc := with(w.configured())
	for name, err := range map[string]error{
		"an older set":     svc.ConfirmLoss(ctx, owner, "p", was.Set),
		"no such provider": svc.ConfirmLoss(ctx, owner, "unknown", now.Set),
		"switched off":     with(nil).ConfirmLoss(ctx, owner, "p", now.Set),
		"another key":      with(map[string]string{"p": "new"}).ConfirmLoss(ctx, owner, "p", now.Set),
	} {
		if !errors.Is(err, ErrStale) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := w.copies(); got != "frozen 6p" {
		t.Error("after a stale confirmation:", got)
	}
	check(t, svc.ConfirmLoss(ctx, owner, "p", now.Set))
	if got := w.copies(); got != "1fg 1p 1f 3p" {
		t.Error("after the confirmation:", got)
	}
	for i, want := range []string{"lost failed", "", "lost failed", "", "", ""} {
		told := []string{"kept owner"}
		if want != "" {
			told = append(told, want)
		}
		wantSaid(t, w.s, core.MovieKey(int64(i+1)), told...)
	}
}

// What is lost is a file. One that every item answered it lacks is lost,
// whatever is open about another file of the torrent.
func TestOutageLostFile(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	l := whole(nil)
	for i := 1; i <= 12; i++ {
		_, h := w.readyFilm(i, "p", "a")
		l.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RoutePresent}
		if i > 3 {
			continue
		}
		k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(100 + i))}, owner))
		check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, FilePath: "extra", FileSize: 2048, BoundBy: BoundByMatch}))
		l.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RouteFailed}
		l.Items[fmt.Sprint("has", i)] = ListedCopy{h.ContentKey, RoutePresent}
		l.Items[fmt.Sprint("open", i)] = ListedCopy{h.ContentKey, RoutePresent}
	}
	l.CopyFacts = func(id, _ string, bound []BoundFile) (out []CopyFact) {
		for _, f := range bound {
			switch {
			case f.Path == "extra":
				out = append(out, CopyLacks)
			case strings.HasPrefix(id, "has"):
				out = append(out, CopyHas)
			default:
				out = append(out, CopyUnknown)
			}
		}
		return out
	}
	w.next(l)
	w.next(l)
	var failed int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes WHERE status='failed'`).Scan(&failed))
	if !frozenAccount(t, w.s) || failed != 0 {
		t.Errorf("frozen=%v, %d copies failed: want a freeze and none", frozenAccount(t, w.s), failed)
	}
}

// A torrent with more finished items than a reading asks for is not compared:
// it makes no outage of two others. What a reading would decide after a day
// counts all the same, before it is written.
func TestOutageManyDuplicates(t *testing.T) {
	w, _ := newListWorld(t)
	l := whole(nil)
	l.Place = map[string]int{}
	for i := 1; i <= 12; i++ {
		_, h := w.readyFilm(i, "p", "a")
		status := RoutePresent
		if i <= 3 {
			status = RouteFailed
		}
		l.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, status}
		for n := range maxMissingChecks + 1 {
			if id := fmt.Sprintf("dup%02d", n); i == 3 {
				l.Items[id], l.Place[id] = ListedCopy{h.ContentKey, RoutePresent}, n+1
			}
		}
	}
	l.CopyFacts = func(_, _ string, bound []BoundFile) []CopyFact {
		return slices.Repeat([]CopyFact{CopyLacks}, len(bound))
	}
	for reading, want := range []string{"12p", "2f 10p", "2f 10p", "2f 10p", "frozen 2f 10p"} {
		w.next(l)
		if got := w.copies(); got != want {
			t.Errorf("reading %d: %s, want %s", reading+1, got, want)
		}
	}
}

// A copy that was let go during a freeze and is bound again after it starts
// anew: what was said against it before does not count.
func TestFreezeForgetsUnbound(t *testing.T) {
	for _, status := range []RouteStatus{RouteFailed, RouteGone} {
		ctx := t.Context()
		s, _, clock := newTestStore(t)
		var keeps []Keep
		var holds []Hold
		for i := 1; i <= 4; i++ {
			k, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
			keeps, holds = append(keeps, k), append(holds, h)
		}
		read := func(bad int) {
			clock.db = clock.db.Add(accountInterval)
			l := whole(nil)
			for i, h := range holds {
				if i >= bad {
					l.Items[fmt.Sprint(i+1)] = ListedCopy{h.ContentKey, RoutePresent}
				} else if status == RouteFailed {
					l.Items[fmt.Sprint(i+1)] = ListedCopy{h.ContentKey, RouteFailed}
				}
			}
			check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
		}
		read(3)
		read(3)
		if !frozenAccount(t, s) {
			t.Fatal("not frozen")
		}
		b := must(s.Bindings(ctx, keeps[0].ID))[0]
		b.KeepRevision = keeps[0].Revision
		check(t, s.Unbind(ctx, b))
		read(0)
		if frozenAccount(t, s) {
			t.Fatal("still frozen")
		}
		b.Revision++
		check(t, s.Bind(ctx, b))
		for reading, want := range []RouteStatus{RoutePresent, status} {
			read(1)
			if r := must(s.AllRoutes(ctx, holds[0].ID))[0]; r.Status != want {
				t.Errorf("%s, reading %d after it was bound again: %s, want %s", status, reading+1, r.Status, want)
			}
		}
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

// A scheduled reading and the owner's confirmation run one after the other,
// also on an install where no reading ever proved an absence, and when the
// reading is the first through another provider entry of the account: the second
// sees what the first wrote.
func TestReadingBesideConfirmation(t *testing.T) {
	for i := range 8 {
		proves, readsFirst, provider := i&1 != 0, i&2 != 0, "p"
		if i&4 != 0 {
			provider = "q"
		}
		t.Run(fmt.Sprintf("absence proved=%v, reading first=%v, through %s", proves, readsFirst, provider), func(t *testing.T) {
			ctx := t.Context()
			w := newLockWorld(t)
			w.account("p", "cred", "a")
			w.account("q", "cred-q", "a")
			var hashes []string
			for i := 1; i <= 4; i++ {
				_, h := w.readyFilm(i, "p", "a")
				hashes = append(hashes, h.ContentKey)
			}
			bad := "list 4!"
			if proves {
				bad = "4!"
			}
			w.outageReading(bad, hashes)
			w.outageReading(bad, hashes)
			set := setOf(t, w.s, "a")
			good := whole(nil)
			good.CanMiss = proves
			for i, hash := range hashes {
				good.Items[fmt.Sprint("item", i+1)] = ListedCopy{hash, RoutePresent}
			}
			read := func(ctx context.Context, s *Store) error {
				return s.CompleteRead(ctx, must(s.StartRead(ctx, provider, "a")), good)
			}
			confirm := func(ctx context.Context, s *Store) error {
				return Service{Store: s}.ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", set)
			}
			first, second := confirm, read
			if readsFirst {
				first, second = read, confirm
			}
			w.clock.db = w.clock.db.Add(accountInterval)
			var err1, err2 error
			if store.DialectOf(w.db) != store.Postgres {
				err1 = first(ctx, w.s) // SQLite serializes writers
				w.clock.db = w.clock.db.Add(time.Second)
				err2 = second(ctx, w.s)
			} else {
				s := *w.s
				ready, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				s.commit = func(tx *sql.Tx) error {
					close(ready)
					<-release
					return tx.Commit()
				}
				go func() { done <- first(ctx, &s) }()
				select {
				case <-ready:
				case err := <-done:
					t.Fatal("the first ended before its commit", err)
				}
				w.clock.db = w.clock.db.Add(time.Second)
				next := w.waits(1, second)
				close(release)
				err1, err2 = <-done, <-next
			}
			check(t, err1)
			if readsFirst != errors.Is(err2, ErrStale) || !readsFirst && err2 != nil {
				t.Fatal(err2)
			}
			if got := w.copies(); got != "4p" {
				t.Error(got)
			}
		})
	}
}
