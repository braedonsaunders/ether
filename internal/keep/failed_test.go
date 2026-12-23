package keep

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func whole(items map[string]ListedCopy) Listing {
	l := observed(nil)
	l.Answered, l.Whole = true, true
	l.Items["other"] = ListedCopy{Hash: hashB, Status: RoutePresent} // an empty account loses nothing
	for id, item := range items {
		l.Items[id] = item
	}
	return l
}

func frozenAccount(t *testing.T, s *Store) bool {
	t.Helper()
	var frozen bool
	check(t, s.db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
	return frozen
}

// Two failed readings need six hours between the end of the first and the
// start of the second.
func TestFailedCopyInterval(t *testing.T) {
	for _, gap := range []time.Duration{0, accountInterval - time.Millisecond, accountInterval, 9 * accountInterval} {
		ctx := t.Context()
		s, db, clock := newTestStore(t)
		_, h := trackedCopy(t, s, 1, "p", "a", "1")
		l := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}})
		clock.db = clock.db.Add(time.Hour)
		first := must(s.StartRead(ctx, "p", "a"))
		clock.db = clock.db.Add(time.Minute)
		check(t, s.CompleteRead(ctx, first, l))
		clock.db = clock.db.Add(gap)
		s = clock.store(db) // the first reading survives a restart
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
		r := must(s.AllRoutes(ctx, h.ID))[0]
		if (r.Status == RouteFailed) != (gap >= accountInterval) || !r.SeenAt.Equal(testEpoch) {
			t.Errorf("after %v: %s, last seen %v", gap, r.Status, r.SeenAt)
		}
	}
}

// Only the scheduled reading counts a failure: a sighting from other work
// can end the run but neither begins nor completes it.
func TestFailedCopySightings(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newTestStore(t)
	_, h := trackedCopy(t, s, 1, "p", "a", "1")
	status := func() RouteStatus { return must(s.AllRoutes(ctx, h.ID))[0].Status }
	failed := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}})
	good := whole(map[string]ListedCopy{"1": {h.ContentKey, RoutePresent}})
	step := func(scheduled bool, l Listing, want RouteStatus) {
		t.Helper()
		clock.db = clock.db.Add(accountInterval)
		if scheduled {
			check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
		} else {
			check(t, s.RecordSightings(ctx, "p", "a", clock.db, l))
		}
		clock.db = clock.db.Add(time.Second)
		if got := status(); got != want {
			t.Fatalf("%s, want %s", got, want)
		}
	}
	step(false, failed, RoutePresent)
	step(false, failed, RoutePresent)
	step(true, failed, RoutePresent) // the first that counts
	step(false, failed, RoutePresent)
	step(false, good, RoutePresent)
	step(true, failed, RoutePresent) // the sighting ended the run
	step(true, failed, RouteFailed)
	step(false, failed, RouteFailed)
	step(false, good, RoutePresent)
	step(true, failed, RoutePresent)
	// An id that names other content says nothing about this copy.
	step(true, whole(map[string]ListedCopy{"1": {"other", RouteFailed}}), RoutePresent)
	step(true, failed, RouteFailed)
	// A match verified the files since: present, and a new run is needed.
	r := must(s.AllRoutes(ctx, h.ID))[0]
	r.Status, r.SeenAt = RoutePresent, clock.db
	check(t, s.PutRoute(ctx, r))
	step(true, failed, RoutePresent)
	step(true, failed, RouteFailed)
}

// An older server that leads writes a sighting without touching the first
// failure, which must not count any more.
func TestFailedCopyOlderServerSighting(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	_, h := trackedCopy(t, s, 1, "p", "a", "1")
	l := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}})
	for i, want := range []RouteStatus{RoutePresent, RoutePresent, RouteFailed} {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
		if got := must(s.AllRoutes(ctx, h.ID))[0].Status; got != want {
			t.Fatalf("reading %d: %s, want %s", i+1, got, want)
		}
		if i == 0 {
			clock.db = clock.db.Add(time.Minute)
			must(db.ExecContext(ctx, `UPDATE keep_routes SET status='present',misses=0,first_miss_at=NULL,seen_at=?,updated_at=?`, ms(clock.db), ms(clock.db)))
		}
	}
}

// What a copy counts as in the outage rule. Of six copies three are in the
// given state, one is really gone and two are there. Three more missing
// make that loss an outage and freeze the account; otherwise the loss
// stands. An account already frozen thaws only when every copy has an
// answer and few are missing.
func TestOutageCountsCopies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listed  bool
		state   RouteStatus // as listed
		exact   bool        // a presence-only account is asked by id for what its list omits
		answer  RouteStatus // to that question
		missing bool        // counts as missing or failed
		says    bool        // counts as an answer
		status  RouteStatus // after two readings
	}{
		{name: "listed finished", listed: true, state: RoutePresent, says: true, status: RoutePresent},
		{name: "listed failed", listed: true, state: RouteFailed, missing: true, says: true, status: RoutePresent},
		{name: "listed downloading or unreadable", listed: true, status: RoutePresent},
		{name: "not listed", missing: true, says: true, status: RoutePresent},
		{name: "not listed, gone by id", exact: true, answer: RouteGone, missing: true, says: true, status: RoutePresent},
		{name: "not listed, no answer by id", exact: true, missing: true, status: RoutePresent},
		{name: "not listed, failed by id", exact: true, answer: RouteFailed, missing: true, says: true, status: RoutePresent},
		{name: "not listed, downloading by id", exact: true, answer: RoutePending, status: RoutePresent},
	} {
		for _, frozen := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, frozen=%v", tc.name, frozen), func(t *testing.T) {
				ctx := t.Context()
				s, db, clock := newTestStore(t)
				var holds []Hold
				for i := 1; i <= 6; i++ {
					_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
					holds = append(holds, h)
				}
				if frozen {
					must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
				}
				for range 2 {
					clock.db = clock.db.Add(accountInterval)
					l := whole(map[string]ListedCopy{"5": {holds[4].ContentKey, RoutePresent}, "6": {holds[5].ContentKey, RoutePresent}})
					l.Uncertain = map[string]bool{}
					for i, h := range holds[:3] {
						if tc.listed {
							l.Items[fmt.Sprint(i+1)] = ListedCopy{h.ContentKey, tc.state}
							l.Uncertain[h.ContentKey] = tc.state != RoutePresent
						}
					}
					if tc.exact {
						l.CanMiss = false
						l.CheckMissing = func(id, _ string) RouteStatus {
							if id == "4" {
								return RouteGone
							}
							return tc.answer
						}
					}
					check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
				}
				want := tc.missing
				if frozen {
					want = tc.missing || !tc.says
				}
				if got := frozenAccount(t, s); got != want {
					t.Errorf("frozen=%v, want %v", got, want)
				}
				for i, h := range holds[:3] {
					if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != tc.status {
						t.Errorf("copy %d is %s, want %s", i+1, r.Status, tc.status)
					}
				}
				if r := must(s.AllRoutes(ctx, holds[3].ID))[0]; !frozen && (r.Status == RouteGone) == tc.missing {
					t.Errorf("the copy that is gone is %s", r.Status)
				}
			})
		}
	}
}

// A failed copy is still read, still protected from removal and can still
// be lost, also after its account or its keep went away for a while.
func TestFailedCopyLifecycle(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newTestStore(t)
	k, h := trackedCopy(t, s, 1, "p", "a", "1")
	check(t, s.RememberAccount(ctx, "p", "key", "a", func() bool { return true }))
	read := func(l Listing, want RouteStatus) {
		t.Helper()
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
		clock.db = clock.db.Add(time.Second)
		if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != want {
			t.Fatalf("%s, want %s", r.Status, want)
		}
	}
	due := func(name string, want bool) {
		t.Helper()
		if at, _, _, _, err := s.NextAccountRead(ctx); err != nil || at.IsZero() == want {
			t.Fatalf("%s: next reading %v, %v", name, at, err)
		}
	}
	failed := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}})
	good := whole(map[string]ListedCopy{"1": {h.ContentKey, RoutePresent}})
	read(failed, RoutePresent)
	read(failed, RouteFailed)
	due("failed", true)
	ref := ItemRef{ProviderID: "p", CredentialFP: "key", ItemID: "1", InfoHash: h.ContentKey, OnAccount: []string{"p"}, Configured: []string{"p"}}
	if !must(s.ItemProtected(ctx, ref)) {
		t.Error("a failed copy lost its protection")
	}
	// The account is replaced and comes back.
	check(t, s.RememberAccount(ctx, "p", "other", "b", func() bool { return true }))
	due("replaced", false)
	check(t, s.PrepareAccountReads(ctx, nil))
	check(t, s.SeedAccountRead(ctx, h.ID))
	due("seeded", true)
	// The title is unbound and bound again.
	b := must(s.Bindings(ctx, k.ID))[0]
	b.KeepRevision = k.Revision
	check(t, s.Unbind(ctx, b))
	due("unbound", false)
	b.Revision++
	check(t, s.Bind(ctx, b))
	due("bound again", true)
	read(good, RoutePresent)
	read(failed, RoutePresent)
	read(failed, RouteFailed)
	// It leaves the account: lost by the same two misses as any copy.
	read(whole(nil), RouteFailed)
	read(failed, RouteFailed) // listed again: the miss is over
	read(whole(nil), RouteFailed)
	read(whole(nil), RouteGone)
	read(failed, RouteGone) // a failed item does not bring a lost copy back
	read(good, RoutePresent)
}

// Owner confirmation takes a failed copy that is now missing too. That it had
// failed stays known; one failure of another copy does not.
func TestFailedCopyConfirmedLoss(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	var holds []Hold
	for i := 1; i <= 6; i++ {
		_, h := w.readyFilm(i, "p", "a")
		holds = append(holds, h)
	}
	list := func(states ...RouteStatus) Listing {
		l := whole(nil)
		for i, status := range states {
			if status != RouteGone {
				l.Items[fmt.Sprint("item", i+1)] = ListedCopy{holds[i].ContentKey, status}
			}
		}
		return l
	}
	const good, failed, gone = RoutePresent, RouteFailed, RouteGone
	outage := list(gone, gone, gone, gone, good, good)
	for i, l := range []Listing{list(failed, good, good, good, good, good), list(failed, failed, good, good, good, good), outage, outage} {
		w.next(l)
		if frozenAccount(t, w.s) != (i >= 2) {
			t.Fatalf("reading %d: frozen=%v", i+1, i < 2)
		}
	}
	check(t, (Service{Store: w.s}).ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", setOf(t, w.s, "a")))
	for i, h := range holds[:4] {
		if r := must(w.s.AllRoutes(ctx, h.ID))[0]; r.Status != gone {
			t.Errorf("copy %d is %s after the confirmation", i+1, r.Status)
		}
		if got := w.firstFailed(fmt.Sprint("item", i+1)); got != (i == 0) {
			t.Errorf("copy %d marked as failed: %v", i+1, got)
		}
	}
}

// The page and the record Play asks agree, on both nodes, through a
// failure and its end. A second copy keeps a title Ready on its own.
func TestFailedCopyEndsReady(t *testing.T) {
	n := newTwoNodes(t)
	ctx := t.Context()
	n.account("p", "cred", "a")
	n.account("q", "credq", "b")
	only, _ := n.readyFilm(1, "p", "a")
	both, h2 := n.readyFilm(2, "p", "a")
	check(t, n.sa.PutRoute(ctx, Route{HoldID: h2.ID, ProviderID: "q", AccountFP: "b", ItemID: "second", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	n.ma.MarkAll()
	n.mb.MarkAll()
	n.both("built")
	read := func(status RouteStatus) {
		n.clock.db = n.clock.db.Add(accountInterval)
		l := whole(map[string]ListedCopy{"item1": {hashOf(1), status}, "item2": {hashOf(2), status}})
		check(t, n.sa.CompleteRead(ctx, must(n.sa.StartRead(ctx, "p", "a")), l))
		n.both(string(status))
	}
	shows := func(name string, want State, routes int) {
		t.Helper()
		row := must(n.sb.Page(ctx, only.ID-1, 1, Evidence{Configured: n.configured()})).Keeps[0].Rows[0]
		if row.State != want {
			t.Errorf("%s: the page says %s, want %s", name, row.State, want)
		}
		if _, ok := n.mb.Lookup(only.TitleKey, AutoSlot); ok != (want.Kind == Ready) {
			t.Errorf("%s: Play's record holds it: %v", name, ok)
		}
		if held, ok := n.mb.Lookup(both.TitleKey, AutoSlot); !ok || len(held.Routes) != routes {
			t.Errorf("%s: the title with a second copy: %v, %d copies", name, ok, len(held.Routes))
		}
	}
	ready := State{Kind: Ready}
	read(RouteFailed)
	shows("one failed reading", ready, 2)
	read(RouteFailed)
	shows("two failed readings", State{Kind: NeedsYou, Need: NeedFailedOnAccount}, 1)
	read(RoutePresent)
	shows("a good reading", ready, 2)
}

// Until the column exists a reading works as before and judges no failure.
func TestFailedCopyBeforeUpgrade(t *testing.T) {
	ctx := t.Context()
	db := must(store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"keep": failedAtStep - 1})))
	t.Cleanup(func() { db.Close() })
	clock := &testClock{t: testEpoch, db: testEpoch}
	s := clock.store(db)
	_, h := trackedCopy(t, s, 1, "p", "a", "1")
	_, lost := trackedCopy(t, s, 2, "p", "a", "2")
	l, asked := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}, "9": {lost.ContentKey, RoutePresent}}), 0
	l.CopyFacts = func(string, string, []BoundFile) []CopyFact { asked++; return []CopyFact{CopyLacks} }
	read := func() {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
	}
	read()
	read()
	if a, b := must(s.AllRoutes(ctx, h.ID))[0].Status, must(s.AllRoutes(ctx, lost.ID))[0].Status; a != RoutePresent || b != RouteGone || asked == 0 {
		t.Fatalf("before the upgrade: %s and %s, %d questions", a, b, asked)
	}
	// Nor does the end of a freeze or a confirmed loss need the column.
	must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
	read()
	if frozenAccount(t, s) {
		t.Fatal("still frozen before the upgrade")
	}
	_, taken := trackedCopy(t, s, 3, "p", "a", "3")
	must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
	must(db.ExecContext(ctx, `UPDATE keep_routes SET misses=1,first_miss_at=1 WHERE hold_id=?`, taken.ID))
	check(t, (Service{Store: s}).ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", setOf(t, s, "a")))
	if r := must(s.AllRoutes(ctx, taken.ID))[0]; r.Status != RouteGone {
		t.Fatalf("confirmed before the upgrade: %s", r.Status)
	}
	check(t, migrateKeep(t, db, 0))
	clock.db = clock.db.Add(lossWindow) // the two that are gone are no outage with it
	read()
	read()
	if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != RouteFailed {
		t.Fatalf("after the upgrade: %s", r.Status)
	}
}

// A reading that turns out partial while items are asked for by id, or
// with more copies than one reading judges, counts no failure.
func TestFailedCopyNeedsWholeAnswers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial bool
		crowd   int
		want    RouteStatus
	}{
		{"whole", false, 0, RouteFailed},
		{"partial by id", true, 0, RoutePresent},
		{"above the bound", false, 16000, RoutePresent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			_, h := trackedCopy(t, s, 1, "p", "a", "1")
			_, omitted := trackedCopy(t, s, 2, "p", "a", "2")
			if tc.crowd > 0 {
				must(db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,selection,seen_at,updated_at,next_due)
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 SELECT r.hold_id,r.provider_id,r.account_fp,'x'||CAST(n.i AS TEXT),r.origin,r.status,r.selection,r.seen_at,r.updated_at,r.next_due
 FROM n CROSS JOIN keep_routes r WHERE r.hold_id=?`, tc.crowd, omitted.ID))
			}
			for range 2 {
				clock.db = clock.db.Add(accountInterval)
				l := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}})
				l.CanMiss = false
				l.CheckMissing = func(string, string) RouteStatus { return "" }
				l.StillAnswered = func() bool { return !tc.partial }
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			for _, r := range must(s.AllRoutes(ctx, h.ID)) {
				if r.Status != tc.want {
					t.Errorf("%s, want %s", r.Status, tc.want)
				}
			}
		})
	}
}

// A failed reading lists the item, so it ends a run of misses, both as the
// first failure and as the one that decides.
func TestFailedCopyEndsMisses(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newTestStore(t)
	_, h := trackedCopy(t, s, 1, "p", "a", "1")
	failed, none := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}}), whole(nil)
	for i, step := range []struct {
		l    Listing
		want RouteStatus
	}{{none, RoutePresent}, {failed, RoutePresent}, {none, RoutePresent}, {failed, RouteFailed}, {none, RouteFailed}, {none, RouteGone}} {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), step.l))
		if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != step.want {
			t.Fatalf("reading %d: %s, want %s", i+1, r.Status, step.want)
		}
	}
}

// Copies that failed long ago are not in the number an outage is measured
// against: three losses among thirteen copies freeze the account when the
// other ten had failed before, as they are all it had left.
func TestOldFailuresHideNoOutage(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	l := whole(nil)
	var holds []Hold
	for i := 1; i <= 13; i++ {
		_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
		holds = append(holds, h)
		if i > 3 {
			l.Items[fmt.Sprint(i)] = ListedCopy{h.ContentKey, RouteFailed}
			must(db.ExecContext(ctx, `UPDATE keep_routes SET status='failed',first_failed_at=seen_at+1 WHERE hold_id=?`, h.ID))
		}
	}
	for range 2 {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
	}
	if !frozenAccount(t, s) {
		t.Error("the last three copies went at once and the account is not frozen")
	}
	for i, h := range holds {
		want := RouteFailed
		if i < 3 {
			want = RoutePresent
		}
		if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != want {
			t.Errorf("copy %d is %s, want %s", i+1, r.Status, want)
		}
	}
}

// A reading taken while the account is frozen, or that looks like an
// outage itself, completes no failure, and the end of a freeze forgets those
// begun before it. What it lists is there all the same: a miss counted before
// is over.
func TestFailedCopiesDuringOutage(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	var holds []Hold
	for i := 1; i <= 6; i++ {
		_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
		holds = append(holds, h)
	}
	// Copies 1 to 3 and copy 6 as given, 4 and 5 finished.
	list := func(three, six RouteStatus) Listing {
		l := whole(nil)
		for i, h := range holds {
			status := three
			if i >= 3 {
				status = RoutePresent
			}
			if i == 5 {
				status = six
			}
			if status != RouteGone {
				l.Items[fmt.Sprint(i+1)] = ListedCopy{h.ContentKey, status}
			}
		}
		return l
	}
	for i, step := range []struct {
		l          Listing
		frozen     bool
		three, six RouteStatus
	}{
		{list(RouteGone, RouteFailed), true, RoutePresent, RoutePresent},     // four of six: an outage, frozen
		{list(RouteGone, RouteFailed), true, RoutePresent, RoutePresent},     // and again
		{list(RouteFailed, ""), true, RoutePresent, RoutePresent},            // frozen, three still failed
		{list(RoutePresent, RouteFailed), false, RoutePresent, RoutePresent}, // ends the freeze, counts nothing
		{list(RoutePresent, RouteFailed), false, RoutePresent, RoutePresent}, // the first that counts
		{list(RouteGone, RouteFailed), true, RoutePresent, RoutePresent},     // an outage does not complete it, it freezes
		{list(RoutePresent, RouteFailed), false, RoutePresent, RoutePresent}, // ends it again
		{list(RoutePresent, RouteFailed), false, RoutePresent, RoutePresent},
		{list(RoutePresent, RouteFailed), false, RoutePresent, RouteFailed},
	} {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), step.l))
		if got := frozenAccount(t, s); got != step.frozen {
			t.Errorf("reading %d: frozen=%v", i+1, got)
		}
		for j, h := range holds {
			want := step.three
			if j == 5 {
				want = step.six
			}
			if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != want {
				t.Errorf("reading %d: copy %d is %s, want %s", i+1, j+1, r.Status, want)
			}
		}
	}
	// Copy 1 missed once, then listed as failed while frozen, then missed
	// once more is not lost.
	must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
	one := list(RoutePresent, RoutePresent)
	for _, status := range []RouteStatus{RouteGone, RouteFailed, RouteGone} {
		one.Items["1"] = ListedCopy{holds[0].ContentKey, status}
		if status == RouteGone {
			delete(one.Items, "1")
		}
		clock.db = clock.db.Add(accountInterval)
		must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1) ON CONFLICT DO NOTHING`))
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), one))
	}
	if r := must(s.AllRoutes(ctx, holds[0].ID))[0]; r.Status != RoutePresent {
		t.Errorf("copy 1 is %s after two misses with a listing between them", r.Status)
	}
}

// Copies lost in the last day that the account lists as failed still count,
// and with one more they are an outage. One listed in a state that says
// nothing does not count, and keeps a freeze.
func TestOutageListedAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		again RouteStatus
		ends  bool
	}{{"failed", RouteFailed, true}, {"unreadable or downloading", "", false}} {
		for _, frozen := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, frozen=%v", tc.name, frozen), func(t *testing.T) {
				ctx := t.Context()
				s, db, clock := newTestStore(t)
				l := whole(nil)
				var holds []Hold
				for i := 1; i <= 8; i++ {
					_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
					holds = append(holds, h)
					if i > 3 {
						l.Items[fmt.Sprint(i)] = ListedCopy{h.ContentKey, RoutePresent}
					}
				}
				read := func() {
					t.Helper()
					clock.db = clock.db.Add(accountInterval)
					check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
				}
				read()
				read()
				if r := must(s.AllRoutes(ctx, holds[0].ID))[0]; r.Status != RouteGone || frozenAccount(t, s) {
					t.Fatalf("three of eight lost: %s", r.Status)
				}
				if frozen {
					must(db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
				} else {
					delete(l.Items, "4")
				}
				for i, h := range holds[:3] {
					l.Items[fmt.Sprint(i+1)] = ListedCopy{h.ContentKey, tc.again}
				}
				read()
				if frozen {
					if got := frozenAccount(t, s); got == tc.ends {
						t.Errorf("frozen=%v after the copies were listed again", got)
					}
					return
				}
				read()
				outage := tc.again == RouteFailed
				if r := must(s.AllRoutes(ctx, holds[3].ID))[0]; (r.Status == RouteGone) == outage || frozenAccount(t, s) != outage {
					t.Errorf("the fourth copy is %s, frozen=%v: want an outage: %v", r.Status, frozenAccount(t, s), outage)
				}
			})
		}
	}
}

// failedStep is one event for the only copy of a title.
type failedStep struct {
	wait time.Duration // since the last step; negative when the clock goes back
	do   string        // "failed", "good" and "none": a reading; "match": a match began an hour ago; "sighting"
	want RouteStatus
}

// Two failures count only without a finished sighting between them,
// whatever the times stored with it.
func TestGoodSightingErasesFirstFailure(t *testing.T) {
	const six = accountInterval
	for name, steps := range map[string][]failedStep{
		"a match that began before the first failed reading ended": {
			{six, "failed", RoutePresent}, {time.Minute, "match", RoutePresent}, {six, "failed", RoutePresent}, {six, "failed", RouteFailed}},
		"the clock goes back, then a good reading": {
			{10 * six, "failed", RoutePresent}, {-5 * six, "good", RoutePresent}, {6 * six, "failed", RoutePresent}, {six, "failed", RouteFailed}},
		"the clock goes back, then a match": {
			{10 * six, "failed", RoutePresent}, {-5 * six, "match", RoutePresent}, {6 * six, "failed", RoutePresent}, {six, "failed", RouteFailed}},
		"the clock goes back, then a sighting": {
			{10 * six, "failed", RoutePresent}, {-5 * six, "sighting", RoutePresent}, {6 * six, "failed", RoutePresent}, {six, "failed", RouteFailed}},
		"a first failure in the future starts again": {
			{10 * six, "failed", RoutePresent}, {-5 * six, "failed", RoutePresent}, {six, "failed", RouteFailed}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, _, clock := newTestStore(t)
			_, h := trackedCopy(t, s, 1, "p", "a", "1")
			good := whole(map[string]ListedCopy{"1": {h.ContentKey, RoutePresent}})
			for i, step := range steps {
				clock.db = clock.db.Add(step.wait)
				switch step.do {
				case "match":
					r := must(s.AllRoutes(ctx, h.ID))[0]
					r.Status, r.SeenAt = RoutePresent, clock.db.Add(-time.Hour)
					check(t, s.PutRoute(ctx, r))
				case "sighting":
					check(t, s.RecordSightings(ctx, "p", "a", clock.db, good))
				default:
					l := good
					if step.do == "failed" {
						l = whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}})
					}
					check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
				}
				if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != step.want {
					t.Fatalf("step %d: %s, want %s", i+1, r.Status, step.want)
				}
			}
		})
	}
}

// An older server does not know the status and takes such a copy off the
// schedule. The next server of this version puts it back.
func TestFailedCopyAfterOlderServer(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	_, h := trackedCopy(t, s, 1, "p", "a", "1")
	k2, loose := trackedCopy(t, s, 2, "p", "a", "2")
	failed := whole(map[string]ListedCopy{"1": {h.ContentKey, RouteFailed}, "2": {loose.ContentKey, RouteFailed}})
	for range 2 {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), failed))
	}
	must(s.RemoveReason(ctx, k2.ID, owner))
	// What the older version does after an account change: every route is
	// due at zero, it arms those it knows and clears the rest.
	must(db.ExecContext(ctx, `UPDATE keep_routes SET next_due=0 WHERE next_due IS NOT NULL`))
	must(db.ExecContext(ctx, `UPDATE keep_routes SET next_due=1 WHERE next_due=0 AND status IN ('present','gone')`))
	must(db.ExecContext(ctx, `UPDATE keep_routes SET next_due=NULL WHERE next_due=0`))
	if at, _, _, _, err := s.NextAccountRead(ctx); err != nil || !at.IsZero() {
		t.Fatalf("still due %v, %v", at, err)
	}
	check(t, s.PrepareAccountReads(ctx, nil))
	at, _, _, hold, err := s.NextAccountRead(ctx)
	if err != nil || at.UnixMilli() != 0 || hold != h.ID {
		t.Fatalf("due %v for hold %d, %v", at, hold, err)
	}
	check(t, s.SeedAccountRead(ctx, hold))
	if at, _, _, hold, err = s.NextAccountRead(ctx); err != nil || !at.Equal(clock.db.Add(accountInterval)) || hold != h.ID {
		t.Fatalf("due %v for hold %d, %v", at, hold, err)
	}
	clock.db = clock.db.Add(accountInterval)
	check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), whole(map[string]ListedCopy{"1": {h.ContentKey, RoutePresent}})))
	if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != RoutePresent {
		t.Errorf("%s after a good reading", r.Status)
	}
}

// A match stored after a reading took its routes, with a later time than
// the reading's own, is not overwritten by what that reading concluded.
func TestReadingKeepsLaterMatch(t *testing.T) {
	for _, group := range []string{"first miss", "loss", "first failure", "failure"} {
		ctx := t.Context()
		s, _, clock := newTestStore(t)
		_, h := trackedCopy(t, s, 1, "p", "a", "1")
		clock.db = clock.db.Add(accountInterval)
		a := must(s.StartRead(ctx, "p", "a"))
		l := whole(nil)
		routes := must(s.readRoutes(ctx, a, &l))
		now := clock.db
		clock.db = clock.db.Add(time.Second)
		match := must(s.AllRoutes(ctx, h.ID))[0]
		match.SeenAt = clock.db
		check(t, s.PutRoute(ctx, match))
		var c readChanges
		switch group {
		case "first miss":
			c.first = routes
		case "loss":
			c.second = routes
		case "first failure":
			c.failing = routes
		case "failure":
			c.failed = routes
		}
		must(s.applyRead(ctx, a, c, now, true))
		r := must(s.readRoutes(ctx, a, &l))
		if len(r) != 1 || r[0].status != RoutePresent || r[0].first.Valid || r[0].firstFailed.Valid || r[0].updated != ms(clock.db) {
			t.Errorf("%s: the match reads %+v", group, r)
		}
	}
}

// readBeside is one reading of account a on provider p. lists names the
// items of torrent 1 it shows: finished, failed ("!"), or neither ("?").
// "part" leaves a row out and "cut" is an answer in part. by is how the
// account proves an item gone: by its list, by its id, or never.
func (w *readyWorld) readBeside(by, lists string, files map[string][]listedFile) (asked string) {
	w.t.Helper()
	w.clock.db = w.clock.db.Add(accountInterval)
	l := whole(nil)
	l.CanMiss = by == "list"
	if by == "id" {
		l.CheckMissing = func(string, string) RouteStatus { return RouteGone }
	}
	for _, id := range strings.Fields(lists) {
		switch id {
		case "part":
			l.CanMiss, l.CheckMissing, l.Whole = false, nil, false
			continue
		case "cut":
			l.CanMiss, l.CheckMissing, l.Whole, l.Answered = false, nil, false, false
			continue
		}
		status := RoutePresent
		if strings.HasSuffix(id, "!") {
			status = RouteFailed
		} else if strings.HasSuffix(id, "?") {
			status = RoutePending
		} else if strings.HasSuffix(id, "*") {
			status = "" // a state or a row that says nothing
		}
		l.Items[strings.TrimRight(id, "!?*")] = ListedCopy{Hash: hashOf(1), Status: status}
	}
	var ids []string
	l.CopyFacts = func(id, _ string, bound []BoundFile) []CopyFact {
		ids = append(ids, id)
		return factsOf(files[id], bound)
	}
	check(w.t, w.s.CompleteRead(w.t.Context(), must(w.s.StartRead(w.t.Context(), "p", "a")), l))
	w.exact("after a reading")
	return strings.Join(ids, " ")
}

// TestNewCopyBesideFailed: a recorded copy that failed is as good as a
// missing one, so the files of the torrent's other finished items decide,
// at once and on every account. The failed one keeps its own count and its
// state. What cannot be used is one question with one answer per torrent.
func TestNewCopyBesideFailed(t *testing.T) {
	const ready, failed, gone = "ready", "needs-you/failed-on-account", "needs-you/gone-from-account"
	e1, e2 := episodeFile(1), episodeFile(2)
	files := map[string][]listedFile{"new": {e1, e2}, "one": {e1}, "other": {episodeFile(8)}, "unread": nil}
	type reading struct{ lists, asked, want string }
	for _, tc := range []struct {
		name     string
		by       string // each way when empty
		also     string // recorded beside "old"
		pack     bool   // two episodes, not one
		readings []reading
		told     string // of the last title
	}{
		{"a finished one beside it", "", "", false, []reading{
			{"old! new", "new", "new:present/0 old:present/0 ready"},
			{"old! new", "", "new:present/0 old:failed/0 ready"},
			{"old! new", "", "new:present/0 old:failed/0 ready"},
			{"old new", "", "new:present/0 old:present/0 ready"},
		}, ""},
		{"one that is still moving", "", "", false, []reading{
			{"old! new?", "", "old:present/0 ready"},
			{"old! new?", "", "old:failed/0 " + failed},
			{"old! new", "new", "new:present/0 old:failed/0 ready"},
		}, "lost failed,found-again"},
		{"one that failed too", "", "", false, []reading{
			{"old! new!", "", "old:present/0 ready"},
			{"old! new!", "", "old:failed/0 " + failed},
			{"old! new", "new", "new:present/0 old:failed/0 ready"},
		}, "lost failed,found-again"},
		{"it recovers", "", "", false, []reading{
			{"old!", "", "old:present/0 ready"},
			{"old!", "", "old:failed/0 " + failed},
			{"old!", "", "old:failed/0 " + failed},
			{"old", "", "old:present/0 ready"},
			{"old", "", "old:present/0 ready"},
		}, "lost failed,found-again"},
		{"deleted and added again, by the list", "list", "", false, []reading{
			{"old!", "", "old:present/0 ready"},
			{"old!", "", "old:failed/0 " + failed},
			{"new", "new", "new:present/0 old:failed/1 ready"},
			{"new", "", "new:present/0 old:gone/2 ready"},
		}, "lost failed,found-again"},
		{"deleted and added again, by its id", "id", "", false, []reading{
			{"old!", "", "old:present/0 ready"},
			{"old!", "", "old:failed/0 " + failed},
			{"new?", "", "old:failed/0 " + failed},
			{"new", "new", "new:present/0 old:failed/1 ready"},
			{"new", "", "new:present/0 old:gone/2 ready"},
		}, "lost failed,found-again"},
		{"deleted and added again, never proven", "never", "", false, []reading{
			{"old!", "", "old:present/0 ready"},
			{"new", "", "old:present/0 ready"}, // not failed yet, and not proven gone
			{"old!", "", "old:failed/0 " + failed},
			{"new part", "new", "new:present/0 old:failed/0 ready"},
			{"new", "", "new:present/0 old:failed/0 ready"},
			{"new", "", "new:present/0 old:failed/0 ready"},
		}, "lost failed,found-again"},
		{"another row was left out", "", "", false, []reading{
			{"old! new part", "new", "new:present/0 old:present/0 ready"},
		}, ""},
		{"an answer in part", "", "", false, []reading{
			{"old! new cut", "", "old:present/0 ready"},
			{"old! new cut", "", "old:present/0 ready"},
		}, ""},
		{"one without the file", "", "", false, []reading{
			{"old! other", "other", "old:present/0 ready"},
			{"old! other", "other", "old:failed/0 " + failed},
			{"old! other", "other", "old:failed/0 " + failed},
		}, "lost failed"},
		{"one that cannot be read", "", "", false, []reading{
			{"old! unread", "unread", "old:present/0 ready"},
			{"old! unread", "unread", "old:present/0 ready"},
			{"old! unread", "unread", "old:present/0 ready"},
			{"old! unread", "unread", "old:present/0 ready"},
			{"old! unread", "unread", "old:failed/0 " + failed}, // a day after the first
			{"old! new unread", "new unread", "new:present/0 old:failed/0 ready"},
		}, "lost failed,found-again"},
		{"a pack, with one file of two", "", "", true, []reading{
			{"old! one", "one", "old:present/0 one:present/0 ready ready"},
			{"old! one", "one", "old:failed/0 one:present/0 ready " + failed},
			{"old! one new", "new one", "new:present/0 old:failed/0 one:present/0 ready ready"},
		}, "lost failed,found-again"},
		{"a second recorded copy is gone", "list", "second", false, []reading{
			{"old! second", "", "old:present/0 second:present/0 ready"},
			{"old!", "", "old:failed/0 second:present/1 ready"},
			{"old!", "", "old:failed/0 second:gone/2 " + failed},
			{"", "", "old:failed/1 second:gone/2 " + failed},
			{"", "", "old:gone/2 second:gone/2 " + gone},
		}, "lost failed"},
		{"a second recorded copy is gone, and a new one is there", "id", "second", false, []reading{
			{"old! new", "new", "new:present/0 old:present/0 second:present/1 ready"},
			{"old! new", "", "new:present/0 old:failed/0 second:gone/2 ready"},
		}, ""},
	} {
		for _, by := range []string{"list", "id", "never"} {
			if tc.by != "" && tc.by != by {
				continue
			}
			t.Run(tc.name+"/"+by, func(t *testing.T) {
				w, _ := newListWorld(t)
				bound := []listedFile{e1}
				if tc.pack {
					bound = append(bound, e2)
				}
				h, keeps := w.pack(bound...)
				if tc.also != "" {
					check(t, w.s.PutRoute(t.Context(), Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: tc.also, Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
				}
				for i, r := range tc.readings {
					asked := w.readBeside(by, r.lists, files)
					got := w.states(h)
					for _, k := range keeps {
						got += " " + w.state(k)
					}
					if got != r.want {
						t.Errorf("reading %d (%s): %s, want %s", i+1, r.lists, got, r.want)
					}
					ids := strings.Fields(asked)
					slices.Sort(ids)
					if asked = strings.Join(ids, " "); asked != r.asked {
						t.Errorf("reading %d (%s) asked %q, want %q", i+1, r.lists, asked, r.asked)
					}
				}
				told := []string{"kept owner"}
				if tc.told != "" {
					told = append(told, strings.Split(tc.told, ",")...)
				}
				wantSaid(t, w.s, keeps[len(keeps)-1].TitleKey, told...)
			})
		}
	}
}

// TestNewCopyOfFailedInTurn: also where a reading proves nothing missing,
// so that no complete reading is counted, each torrent has its turn within
// the budget: one whose other item is asked for ever keeps out no other.
func TestNewCopyOfFailedInTurn(t *testing.T) {
	w, _ := newListWorld(t)
	const n = maxMissingChecks + 4
	items := map[string]ListedCopy{}
	for i := 1; i <= n; i++ {
		_, h := trackedCopy(t, w.s, i, "p", "a", fmt.Sprint(i))
		items[fmt.Sprint(i)] = ListedCopy{Hash: h.ContentKey, Status: RouteFailed}
		items[fmt.Sprintf("new%02d", i)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
	}
	seen := map[string]bool{}
	for range 6 {
		w.clock.db = w.clock.db.Add(accountInterval + time.Minute)
		l := whole(items)
		l.CanMiss = false
		asked := 0
		l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
			asked++
			seen[id] = true
			return []CopyFact{CopyLacks}
		}
		check(t, w.s.CompleteRead(t.Context(), must(w.s.StartRead(t.Context(), "p", "a")), l))
		if asked != maxMissingChecks {
			t.Errorf("asked for %d copies", asked)
		}
	}
	if len(seen) != n {
		t.Errorf("%d of %d torrents had a turn", len(seen), n)
	}
}

// TestFailedCopyBesideMissing: of six torrents one is really gone and two
// have a failed copy and one that is gone. The failed items are on the
// account, so the loss is no outage, and each copy that is gone counts.
func TestFailedCopyBesideMissing(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newTestStore(t)
	l := whole(nil)
	var holds []Hold
	for i := 1; i <= 9; i++ {
		_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
		holds = append(holds, h)
		switch {
		case i < 3:
			check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("second", i), Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
			l.Items[fmt.Sprint(i)] = ListedCopy{h.ContentKey, RouteFailed}
		case i > 3:
			l.Items[fmt.Sprint(i)] = ListedCopy{h.ContentKey, RoutePresent}
		}
	}
	for range 2 {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
	}
	if frozenAccount(t, s) {
		t.Error("the account is frozen")
	}
	for i, h := range holds {
		want := []string{"failed gone", "failed gone", "gone", "present", "present", "present", "present", "present", "present"}[i]
		var got []string
		for _, r := range must(s.AllRoutes(ctx, h.ID)) {
			got = append(got, string(r.Status))
		}
		if slices.Sort(got); strings.Join(got, " ") != want {
			t.Errorf("torrent %d: %v, want %s", i+1, got, want)
		}
	}
}

// TestManyFailedToldOnce: when many copies of an account fail and come
// back, too few for an outage, each title is told lost once and found again once, however many
// readings say the same.
func TestManyFailedToldOnce(t *testing.T) {
	w, _ := newListWorld(t)
	var keeps []Keep
	items := map[string]ListedCopy{}
	for i := 1; i <= 12; i++ {
		k, _ := w.readyFilm(i, "p", "a")
		keeps = append(keeps, k)
		items[fmt.Sprint("item", i)] = ListedCopy{Hash: hashOf(i)}
	}
	others := map[string]ListedCopy{}
	w.healthy(13, 50, others)
	for _, status := range []RouteStatus{RouteFailed, RouteFailed, RouteFailed, RouteFailed, "", RouteFailed, RoutePresent, RoutePresent, RouteFailed, RoutePresent} {
		for id, item := range items {
			item.Status = status
			items[id] = item
		}
		l := whole(items)
		maps.Copy(l.Items, others)
		w.next(l)
		w.exact(string(status))
	}
	for _, k := range keeps {
		wantSaid(t, w.s, k.TitleKey, "kept owner", "lost failed", "found-again")
	}
	if frozenAccount(t, w.s) {
		t.Error("the account is frozen")
	}
}
