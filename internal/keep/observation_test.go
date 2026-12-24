package keep

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func trackedCopy(t *testing.T, s *Store, n int, provider, account, id string) (Keep, Hold) {
	t.Helper()
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(n))}, owner))
	h := must(s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: fmt.Sprintf("%040x", n)}))
	check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: provider, AccountFP: account, ItemID: id, Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, FilePath: "movie", FileSize: 1024, BoundBy: BoundByMatch}))
	return k, h
}

func TestObservationSchedule(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	k, _ := trackedCopy(t, s, 1, "p", "a", "1")
	var due int64
	check(t, db.QueryRowContext(ctx, "SELECT next_due FROM keep_routes WHERE provider_id='p'").Scan(&due))
	if due != ms(clock.db.Add(6*time.Hour)) {
		t.Fatal(due)
	}
	must(s.RemoveReason(ctx, k.ID, owner))
	var active bool
	check(t, db.QueryRowContext(ctx, "SELECT next_due IS NOT NULL FROM keep_routes WHERE provider_id='p'").Scan(&active))
	if active {
		t.Fatal("unbound route left a deadline")
	}
}

func TestObservationMigration(t *testing.T) {
	checkIndexAfterListening(t, 10, "keep_routes_due")
	checkIndexAfterListening(t, 11, "keep_routes_account", "keep_routes_item")
}

func TestObservationIdentity(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	_, h := trackedCopy(t, s, 1, "p", "a", "1")
	for _, tc := range []struct {
		credential, user, want string
		current, park          bool
	}{
		{"first", "a", "a", true, false},
		{"second", "a", "", false, false},
		{"second", "a", "a", true, false},
		{"second", "b", "b", true, true},
		{"first", "a", "a", true, false},
	} {
		err := s.RememberAccount(ctx, "p", tc.credential, tc.user, func() bool { return tc.current })
		if tc.current != (err == nil) {
			t.Fatal(tc, err)
		}
		s = clock.store(db)
		if got := must(s.AccountIdentity(ctx, "p", tc.credential)); got != tc.want {
			t.Errorf("%v: got %q", tc, got)
		}
		at, _, _, _, err := s.NextAccountRead(ctx)
		if err != nil || at.IsZero() != tc.park || must(s.AllRoutes(ctx, h.ID))[0].Status != RoutePresent {
			t.Fatal(tc, at, err)
		}
	}
}

func TestObservationUpgrade(t *testing.T) {
	ctx := t.Context()
	s, db, _ := newTestStore(t)
	k, h := trackedCopy(t, s, 1, "p", "a", "1")
	for _, bound := range []bool{true, false} {
		if !bound {
			must(s.RemoveReason(ctx, k.ID, owner))
		}
		_, err := db.ExecContext(ctx, "UPDATE keep_routes SET next_due=0")
		check(t, err)
		check(t, s.SeedAccountRead(ctx, h.ID))
		at, _, _, _, err := s.NextAccountRead(ctx)
		if err != nil || at.IsZero() == bound || at.UnixMilli() == 0 {
			t.Fatal(bound, at, err)
		}
	}
}

// Two negatives need six hours between the first completion and the next
// start. A mass disappearance freezes before any of its routes go missing.
func TestObservationLoss(t *testing.T) {
	for _, tc := range []struct {
		name           string
		total, missing int
		gap            time.Duration
		gone           bool
	}{
		{"early", 3, 1, 6*time.Hour - time.Millisecond, false},
		{"boundary", 3, 1, 6 * time.Hour, true},
		{"exact early", 3, 1, 6*time.Hour - time.Millisecond, false},
		{"exact boundary", 3, 1, 6 * time.Hour, true},
		{"one of one", 1, 1, 6 * time.Hour, false}, // the account lists nothing
		{"one of two", 2, 1, 6 * time.Hour, true},
		{"two of three", 3, 2, 6 * time.Hour, true},
		{"two of four", 4, 2, 6 * time.Hour, true},
		{"three of four", 4, 3, 6 * time.Hour, false},
		{"three of six", 6, 3, 6 * time.Hour, false},
		{"three of seven", 7, 3, 6 * time.Hour, true},
		{"two of nine", 9, 2, 6 * time.Hour, true},
		{"five of nine", 9, 5, 6 * time.Hour, false},
		{"half", 8, 4, 6 * time.Hour, false},
		{"below half", 9, 4, 6 * time.Hour, true},
		{"ten tracked", 10, 3, 6 * time.Hour, false},
		{"quarter", 40, 10, 6 * time.Hour, false},
		{"below quarter", 41, 10, 6 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			items := observed(nil)
			if strings.HasPrefix(tc.name, "exact ") {
				items.CanMiss = false
				items.CheckMissing = func(id, hash string) RouteStatus {
					clock.db = clock.db.Add(time.Second)
					return RouteGone
				}
			}
			var holds []Hold
			for i := 1; i <= tc.total; i++ {
				id := fmt.Sprint(i)
				_, h := trackedCopy(t, s, i, "p", "a", id)
				holds = append(holds, h)
				if i > tc.missing {
					items.Items[id] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
				}
			}
			clock.db = clock.db.Add(time.Hour)
			first := must(s.StartRead(ctx, "p", "a"))
			clock.db = clock.db.Add(time.Minute)
			check(t, s.CompleteRead(ctx, first, items))
			clock.db = clock.db.Add(tc.gap)
			s = clock.store(db)
			check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), items))
			var frozen bool
			check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen != (!tc.gone && tc.gap >= accountInterval) {
				t.Fatalf("%d of %d missing, frozen=%v", tc.missing, tc.total, frozen)
			}
			for i, h := range holds {
				r := must(s.AllRoutes(ctx, h.ID))[0]
				if (r.Status == RouteGone) != (i < tc.missing && tc.gone) || i < tc.missing && !r.SeenAt.Equal(testEpoch) {
					t.Fatalf("item %d status=%s misses=%d seen=%v, want gone=%v", i+1, r.Status, r.Misses, r.SeenAt, tc.gone)
				}
			}
		})
	}
}

// An account that lists nothing at all is not believed about even one kept
// copy. The owner decides, or a later reading that lists something: what is
// still missing then has to be missed twice again.
func TestObservationEmptyAnswer(t *testing.T) {
	for _, tc := range []struct {
		name          string
		total         int
		exact         bool // each missing item is asked for by its id
		change        func(*Listing)
		frozen, wrote bool
	}{
		{"one title", 1, false, func(*Listing) {}, true, false},
		{"two titles", 2, false, func(*Listing) {}, true, false},
		{"one title, asked by id", 1, true, func(*Listing) {}, true, false},
		{"another item is listed", 1, false, func(l *Listing) { l.Items["other"] = ListedCopy{Hash: hashB, Status: RoutePresent} }, false, true},
		{"another item is listed, asked by id", 1, true, func(l *Listing) { l.Items["other"] = ListedCopy{Hash: hashB, Status: RoutePresent} }, false, true},
		{"another item is queued", 1, false, func(l *Listing) { l.Uncertain = map[string]bool{hashB: true} }, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			for i := 1; i <= tc.total; i++ {
				trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
			}
			read := func(change func(*Listing)) {
				clock.db = clock.db.Add(accountInterval)
				l := observed(nil)
				if tc.exact {
					l.CanMiss, l.CheckMissing = false, func(string, string) RouteStatus { return RouteGone }
				}
				change(&l)
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			expect := func(when string, frozen bool, gone int) {
				t.Helper()
				var f bool
				var n int
				check(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_account_freezes),(SELECT COUNT(*) FROM keep_routes WHERE status='gone')`).Scan(&f, &n))
				if f != frozen || n != gone {
					t.Fatalf("%s: frozen %t with %d gone, want %t with %d", when, f, n, frozen, gone)
				}
			}
			gone := 0
			if tc.wrote {
				gone = tc.total
			}
			read(tc.change)
			expect("first reading", tc.frozen, 0)
			read(tc.change)
			expect("second reading", tc.frozen, gone)
			if !tc.frozen {
				return
			}
			other := func(l *Listing) { l.Items["other"] = ListedCopy{Hash: hashB, Status: RoutePresent} }
			read(other)
			expect("something is listed", false, 0)
			read(other)
			expect("missed once since", false, 0)
			read(other)
			expect("missed twice since", false, tc.total)
		})
	}
}

func observed(items map[string]RouteStatus) Listing {
	l := Listing{Items: map[string]ListedCopy{}, CanMiss: true, Current: func() bool { return true }}
	for id, status := range items {
		l.Items[id] = ListedCopy{Hash: "abc", Status: status}
	}
	return l
}

// Reappearances reset even on partial walks, but only a complete recovery
// clears the account freeze. Neither a replay nor an old owner action can
// confirm a newer disappearance.
func TestObservationRecovery(t *testing.T) {
	for _, byOwner := range []bool{false, true} {
		t.Run(fmt.Sprint(byOwner), func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			_, h := trackedCopy(t, s, 1, "p", "a", "1")
			_, second := trackedCopy(t, s, 2, "p", "a", "2")
			_, third := trackedCopy(t, s, 3, "p", "a", "3")
			read := func(canMiss, seen bool) {
				clock.db = clock.db.Add(accountInterval)
				l := observed(nil)
				l.CanMiss = canMiss
				if seen {
					for i, hold := range []Hold{h, second, third} {
						l.Items[fmt.Sprint(i+1)] = ListedCopy{Hash: hold.ContentKey, Status: RoutePresent}
					}
				}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			frozen := func() int64 {
				var at int64
				check(t, db.QueryRowContext(ctx, "SELECT COALESCE((SELECT frozen_at FROM keep_account_freezes WHERE account_fp='a'),0)").Scan(&at))
				return at
			}
			read(true, false)
			at := clock.db
			read(false, true)
			read(true, false)
			if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Misses != 1 || !r.SeenAt.Equal(clock.db.Add(-accountInterval)) {
				t.Fatal(r)
			}
			read(true, false)
			if frozen() != ms(at) {
				t.Fatal("not frozen since the first reading")
			}
			s = clock.store(db)
			read(true, false)
			if frozen() != ms(at) {
				t.Fatal("freeze changed on restart")
			}
			svc := Service{Store: s}
			if err := svc.ConfirmLoss(ctx, Principal{}, "p", setOf(t, s, "a")); err != ErrForbidden {
				t.Fatal(err)
			}
			if err := svc.ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", "another"); err != ErrStale {
				t.Fatal(err)
			}
			if byOwner {
				check(t, svc.ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", setOf(t, s, "a")))
				if must(s.AllRoutes(ctx, h.ID))[0].Status != RouteGone {
					t.Fatal("confirmation ignored")
				}
			} else {
				read(false, true)
				if frozen() == 0 {
					t.Fatal("partial cleared freeze")
				}
				read(true, true)
			}
			if frozen() != 0 {
				t.Fatal("still frozen")
			}
			read(true, true)
			if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Status != RoutePresent || !r.SeenAt.Equal(clock.db) || r.Misses != 0 {
				t.Fatal(r)
			}
		})
	}
}

func TestObservationWindow(t *testing.T) {
	for _, tc := range []struct {
		name             string
		delay            time.Duration
		returned, freeze bool
	}{
		{"staggered", 12 * time.Hour, false, true},
		{"same pack different episode", 12 * time.Hour, false, true},
		{"exact same pack different episode", 12 * time.Hour, false, true},
		{"returned within window", 12 * time.Hour, true, false},
		{"expired before the second torrent", 31 * time.Hour, false, false},
		{"expired in the freeze", 25 * time.Hour, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			var holds []Hold
			for i := 1; i <= 6; i++ {
				_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
				holds = append(holds, h)
			}
			otherEpisode := strings.HasSuffix(tc.name, "same pack different episode")
			if otherEpisode {
				must(db.ExecContext(ctx, "UPDATE keep_bindings SET file_path='S01E01.mkv' WHERE hold_id=?", holds[0].ID))
				check(t, s.PutRoute(ctx, Route{HoldID: holds[0].ID, ProviderID: "p", AccountFP: "a", ItemID: "1b", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{"S01E02.mkv"}}}))
			}
			// The same account under another provider ID and an extra binding
			// for the same pack must not change either side of the ratio.
			check(t, s.PutRoute(ctx, Route{HoldID: holds[3].ID, ProviderID: "alias", AccountFP: "a", ItemID: "4", Origin: OriginMatched, Status: RoutePresent}))
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(7)}, owner))
			check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: holds[3].ID, FilePath: "other", BoundBy: BoundByMatch}))
			for i, delay := range []time.Duration{accountInterval, accountInterval, tc.delay - accountInterval, accountInterval} {
				clock.db = clock.db.Add(delay)
				l := observed(nil)
				if strings.HasPrefix(tc.name, "exact ") {
					l.CanMiss = false
					l.CheckMissing = func(id, hash string) RouteStatus { return RouteGone }
				}
				if otherEpisode {
					l.Items["1b"] = ListedCopy{Hash: holds[0].ContentKey, Status: RoutePresent}
				}
				if tc.returned && i >= 2 {
					l.Items["1"] = ListedCopy{Hash: holds[0].ContentKey, Status: RoutePresent}
				}
				for n := 2; n <= 6; n++ {
					if n > 3 || i < 2 {
						l.Items[fmt.Sprint(n)] = ListedCopy{Hash: holds[n-1].ContentKey, Status: RoutePresent}
					}
				}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			var frozen bool
			check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen != tc.freeze || (must(s.AllRoutes(ctx, holds[0].ID))[0].Status == RoutePresent) != tc.returned {
				t.Fatal(frozen)
			}
		})
	}
}

// Two holds lose an extra copy each, then a third loses its only copy.
// Only the third hold is missing unless the other two lack a survivor.
func TestObservationLastCopy(t *testing.T) {
	for _, tc := range []struct {
		name, provider string
		freeze         bool
	}{
		{"survivors", "p", false},
		{"survivors on alias", "alias", false},
		{"unverified replacements", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			l := observed(nil)
			var holds []Hold
			for i := 1; i <= 6; i++ {
				id := fmt.Sprint(i)
				_, h := trackedCopy(t, s, i, "p", "a", id)
				holds = append(holds, h)
				if i <= 2 {
					if tc.provider == "" {
						continue
					}
					id += "-extra"
					check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: tc.provider, AccountFP: "a", ItemID: id, Selection: Selection{Paths: []string{"movie"}}, Origin: OriginMatched, Status: RoutePresent}))
				}
				l.Items[id] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
			}
			readTwice := func() {
				t.Helper()
				for range 2 {
					clock.db = clock.db.Add(accountInterval)
					check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
				}
			}
			readTwice()
			if tc.provider == "" {
				for i, h := range holds[:2] {
					l.Items[fmt.Sprint(i+1)+"-extra"] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
				}
			}
			delete(l.Items, "3")
			readTwice()
			var frozen bool
			check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen != tc.freeze {
				t.Fatalf("frozen=%v, want %v", frozen, tc.freeze)
			}
			for i, h := range holds {
				for _, r := range must(s.AllRoutes(ctx, h.ID)) {
					wantGone := i < 2 && r.ItemID == fmt.Sprint(i+1) || i == 2 && !tc.freeze
					if (r.Status == RouteGone) != wantGone {
						t.Errorf("item %s status %s, want gone=%v", r.ItemID, r.Status, wantGone)
					}
				}
			}
		})
	}
}

func TestObservationDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name          string
		item          string
		other         bool
		first, second RouteStatus
	}{
		{"surviving item", "2", false, RouteGone, RoutePresent},
		{"unverified new id", "3", false, RoutePresent, RoutePresent},
		{"reused id", "1", true, RoutePresent, RouteGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, _, clock := newTestStore(t)
			_, h := trackedCopy(t, s, 1, "p", "a", "1")
			check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "2", Selection: Selection{All: true}, Origin: OriginAdded, Status: RoutePresent}))
			hash := h.ContentKey
			if tc.other {
				hash = hashB
			}
			for range 2 {
				clock.db = clock.db.Add(accountInterval)
				l := observed(nil)
				l.Items[tc.item] = ListedCopy{Hash: hash, Status: RoutePresent}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			rs := must(s.AllRoutes(ctx, h.ID))
			if len(rs) != 2 || rs[0].Status != tc.first || rs[1].Status != tc.second || rs[1].Origin != OriginAdded {
				t.Fatal(rs)
			}
			if tc.item == "2" {
				var routes []FileRoute
				for _, r := range rs {
					routes = append(routes, FileRoute{r.Status, r.Selection.Covers("movie")})
				}
				if StateOf(Input{Bound: true, Payload: true, Routes: routes}).Kind != Ready {
					t.Fatal("survivor lost")
				}
			}
		})
	}
}

func TestObservationPlans(t *testing.T) {
	ctx := t.Context()
	s, db, _ := newTestStore(t)
	trackedCopy(t, s, 1, "p", "a", "1")
	_, err := db.ExecContext(ctx, `WITH RECURSIVE history(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM history WHERE n<4000)
 INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,status,origin,updated_at,next_due)
 SELECT h.id,'p',CASE WHEN n<=400 THEN 'other'||CAST(n AS TEXT) ELSE 'a' END,
 'old'||CAST(n AS TEXT),'present','matched',1,CASE WHEN n<=400 THEN n END FROM keep_holds h CROSS JOIN history`)
	check(t, err)
	_, err = db.ExecContext(ctx, "ANALYZE keep_routes")
	check(t, err)
	for _, q := range []planRow{
		{"earliest", "keep_routes_read", earliestAccountSQL, nil},
		{"replaced accounts", "keep_routes_read", `UPDATE keep_routes SET next_due=0 WHERE ` + leftAccounts, nil},
		{"selective", "keep_routes_account", trackedRoutesSQL(true), []any{"other1"}},
		{"common", "keep_routes_account", trackedRoutesSQL(true), []any{"a"}},
		{"frozen", "keep_routes_account", frozenSetSQL(true), []any{"other1"}},
	} {
		plan := explain(t, db, q.query, q.args)
		// For the fingerprint that dominates history PostgreSQL can
		// use the other partial index with both conditions in the index.
		if q.name == "common" && strings.Contains(plan, "keep_routes_read") && strings.Contains(plan, "Index Cond:") && strings.Contains(plan, "account_fp =") {
			continue
		}
		if !strings.Contains(plan, q.index) {
			t.Errorf("%s: %s", q.name, plan)
		}
	}
}

// The write of a reading compares no copy with every name of a group, also
// while the statistics know nothing of the copies: many titles were just
// kept.
func TestObservationWritePlan(t *testing.T) {
	ctx := t.Context()
	s, db, _ := newTestStore(t)
	trackedCopy(t, s, 1, "p", "a", "1")
	pg := store.DialectOf(db) == store.Postgres
	if pg {
		must(db.ExecContext(ctx, `ALTER TABLE keep_routes SET (autovacuum_enabled=false)`))
	}
	must(db.ExecContext(ctx, `ANALYZE keep_routes`))
	must(db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<10000)
 INSERT INTO keep_holds(id,protocol,content_key,created_at) SELECT i+100,'torrent','content'||CAST(i AS TEXT),1 FROM n`))
	must(db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,status,origin,updated_at,next_due)
 SELECT id,'p','a','item'||CAST(id AS TEXT),'present','matched',1,1 FROM keep_holds WHERE id>100`))
	const n = 300
	args := []any{2}
	for i := range n {
		args = append(args, "p", 102+i, fmt.Sprint("item", 102+i), 1)
	}
	query := readWriteSQL(store.DialectOf(db), "misses=0,first_miss_at=NULL", n)
	args = append(args, "a")
	plans := map[string]string{"custom": explain(t, db, query, args)}
	if pg {
		plans["generic"] = genericPlan(t, db, query)
	}
	for mode, plan := range plans {
		if strings.Contains(plan, "Join Filter") || !pg && !strings.Contains(plan, "LIST SUBQUERY") {
			t.Errorf("%s: every copy is compared with every name:\n%s", mode, plan)
		}
	}
	if got := must(changedRows(db.ExecContext(ctx, query, args...))); got != n {
		t.Errorf("%d copies written, want %d", got, n)
	}
}

// Failed copies off the schedule are found through the torrents that are
// kept, and what a reading says of a torrent is written through its hold: a
// large history of other routes is not walked.
func TestUnscheduledFailuresPlan(t *testing.T) {
	ctx := t.Context()
	s, db, _ := newTestStore(t)
	trackedCopy(t, s, 1, "p", "a", "1")
	must(db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<4000)
 INSERT INTO keep_holds(protocol,content_key,created_at) SELECT 'torrent','old'||CAST(i AS TEXT),1 FROM n`))
	must(db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,status,origin,updated_at)
 SELECT id,'p','a','old'||CAST(id AS TEXT),'present','matched',1 FROM keep_holds WHERE content_key LIKE 'old%'`))
	for _, table := range []string{"keep_holds", "keep_routes", "keep_bindings"} {
		must(db.ExecContext(ctx, "ANALYZE "+table))
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`UPDATE keep_routes SET next_due=0 WHERE ` + unscheduledFailures, nil},
		{markOpenSQL(2), []any{1, 1, "a", 1, 2}},
	} {
		plan := explain(t, db, q.query, q.args)
		if strings.Contains(plan, "SCAN keep_routes") || strings.Contains(plan, "Seq Scan on keep_routes") {
			t.Errorf("%s: %s", q.query, plan)
		}
	}
}

func TestObservationChangeDuringRead(t *testing.T) {
	for _, event := range []string{"rotation", "unkeep", "refresh", "leadership", "reload", "reload during lookup", "partial"} {
		t.Run(event, func(t *testing.T) {
			ctx := t.Context()
			s, _, clock := newTestStore(t)
			k, h := trackedCopy(t, s, 1, "p", "a", "1")
			l := observed(nil)
			check(t, s.RememberAccount(ctx, "p", "key", "a", l.Current))
			clock.db = clock.db.Add(accountInterval)
			check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			clock.db = clock.db.Add(accountInterval)
			a := must(s.StartRead(ctx, "p", "a"))
			clock.db = clock.db.Add(time.Minute)
			want := 0
			switch event {
			case "rotation":
				want = 1
				check(t, s.RememberAccount(ctx, "p", "new", "a", l.Current))
				l.Current = func() bool { return false } // replaced entry
			case "unkeep":
				want = 1
				must(s.RemoveReason(ctx, k.ID, owner))
			case "refresh":
				r := must(s.AllRoutes(ctx, h.ID))[0]
				r.SeenAt = clock.db
				check(t, s.PutRoute(ctx, r))
			case "leadership":
				s = s.AsLeader("stale", 123)
				want = 1
			case "reload during lookup":
				want = 1
				current := true
				l.Current = func() bool { return current }
				l.CanMiss = false
				l.CheckMissing = func(id, hash string) RouteStatus {
					current = false
					return RouteGone
				}
			case "reload":
				l.Current = func() bool { return false }
				want = 1
			case "partial":
				l.Items["1"] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
				check(t, s.RecordSightings(ctx, "p", "a", clock.db, l))
				delete(l.Items, "1")
			}
			err := s.CompleteRead(ctx, a, l)
			if event == "leadership" || event == "reload" || event == "reload during lookup" || event == "rotation" {
				if !errors.Is(err, ErrStale) {
					t.Fatal(err)
				}
			} else {
				check(t, err)
			}
			if r := must(s.AllRoutes(ctx, h.ID))[0]; r.Misses != want || r.Status != RoutePresent {
				t.Fatal(r)
			}
		})
	}
}

func TestObservationEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		status   RouteStatus
	}{
		{"pending", "1", RoutePending}, {"itemless", "", RouteCached},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, _, _ := newTestStore(t)
			_, h := trackedCopy(t, s, 1, "p", "a", tc.id)
			r := must(s.AllRoutes(ctx, h.ID))[0]
			r.Status = tc.status
			check(t, s.PutRoute(ctx, r))
			at, _, _, _, err := s.NextAccountRead(ctx)
			if err != nil || !at.IsZero() {
				t.Fatal(at, err)
			}
		})
	}
}

// Both sides of the outage ratio count holds across all aliases. An
// old loss ages out on its own clock regardless of account maintenance.
func TestObservationAccountShare(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		total, old, first, second int
		alias                     int
		freeze                    bool
	}{
		{"split across aliases", 12, 0, 3, 3, 3, true},
		{"another first negative", 12, 0, 2, 3, 0, true},
		{"rotate", 6, 2, 1, 1, 0, false},
		{"seed", 6, 2, 1, 1, 0, false},
		{"unpark", 6, 2, 1, 1, 0, false},
		{"rebind", 6, 2, 1, 1, 0, false},
		{"stale small denominator", 7, 4, 3, 3, 0, true},
		{"stale large denominator", 41, 31, 10, 10, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			var holds []Hold
			var k Keep
			for i := 1; i <= tc.total; i++ {
				provider := "p"
				if i == tc.alias {
					provider = "alias"
				}
				title, h := trackedCopy(t, s, i, provider, "a", fmt.Sprint(i))
				if i == 1 {
					k = title
				}
				holds = append(holds, h)
			}
			check(t, s.RememberAccount(ctx, "p", "key", "a", func() bool { return true }))
			read := func(missing int) {
				clock.db = clock.db.Add(accountInterval)
				l := observed(nil)
				for i, h := range holds {
					if i >= missing {
						l.Items[fmt.Sprint(i+1)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
					}
				}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			if tc.old > 0 {
				read(tc.old)
				read(tc.old)
				if tc.old >= 3 {
					check(t, (Service{Store: s}).ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", setOf(t, s, "a")))
				}
				lostAt := clock.db
				clock.db = clock.db.Add(30 * 24 * time.Hour)
				switch tc.name {
				case "rotate":
					check(t, s.RememberAccount(ctx, "p", "new", "a", func() bool { return true }))
				case "unpark", "seed":
					if tc.name == "unpark" {
						must(db.ExecContext(ctx, "UPDATE keep_routes SET next_due=-1"))
						check(t, s.PrepareAccountReads(ctx, nil))
					} else {
						must(db.ExecContext(ctx, "UPDATE keep_routes SET next_due=0"))
					}
					for _, h := range holds {
						check(t, s.SeedAccountRead(ctx, h.ID))
					}
				case "rebind":
					b := must(s.Bindings(ctx, k.ID))[0]
					b.KeepRevision = k.Revision
					check(t, s.Unbind(ctx, b))
					b.Revision++
					check(t, s.Bind(ctx, b))
				}
				var firstAt, goneAt int64
				check(t, db.QueryRowContext(ctx, "SELECT first_miss_at,gone_at FROM keep_routes WHERE item_id='1'").Scan(&firstAt, &goneAt))
				if firstAt != ms(lostAt.Add(-accountInterval)) || goneAt != ms(lostAt) {
					t.Fatal("loss evidence changed", firstAt, goneAt)
				}
			}
			read(tc.old + tc.first)
			read(tc.old + tc.second)
			var frozen bool
			check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen != tc.freeze {
				t.Fatalf("freeze=%v, want %v", frozen, tc.freeze)
			}
			for i, h := range holds {
				r := must(s.AllRoutes(ctx, h.ID))[0]
				if (r.Status == RouteGone) != (i < tc.old || !tc.freeze && i < tc.old+tc.first) {
					t.Fatalf("item %d status %s", i+1, r.Status)
				}
			}
		})
	}
}

// The same reading decides recovery for all aliases. Recovery discards
// every outstanding miss. Owner confirmation accepts the current set.
func TestObservationAccountRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, provider  string
		from, to        int // inclusive missing ids on the reading after the freeze
		rotate, confirm bool
	}{
		{"one permanent loss", "p", 1, 1, false, false},
		{"swap back", "p", 1, 0, true, false},
		{"other alias sees recovery", "alias", 1, 0, false, false},
		{"owner after rotation", "p", 1, 3, true, true},
		{"owner after changed list", "alias", 2, 4, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, clock := newTestStore(t)
			swapBack := tc.name == "swap back"
			var holds []Hold
			for i := 1; i <= 6; i++ {
				provider := "p"
				if i == 6 && !swapBack {
					provider = "alias"
				}
				_, h := trackedCopy(t, s, i, provider, "a", fmt.Sprint(i))
				holds = append(holds, h)
			}
			check(t, s.RememberAccount(ctx, "p", "key", "a", func() bool { return true }))
			read := func(provider string, from, to int, rotate bool) {
				clock.db = clock.db.Add(accountInterval)
				a := must(s.StartRead(ctx, provider, "a"))
				l := observed(nil)
				if rotate {
					check(t, s.RememberAccount(ctx, provider, "new", "a", l.Current))
				}
				for i, h := range holds {
					if i+1 < from || i+1 > to {
						l.Items[fmt.Sprint(i+1)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
					}
				}
				check(t, s.CompleteRead(ctx, a, l))
			}
			route := func(i int) Route { return must(s.AllRoutes(ctx, holds[i-1].ID))[0] }
			missing := 3
			if swapBack {
				missing = len(holds)
			}
			read("p", 1, missing, false)
			at := clock.db
			read("p", 1, missing, false)
			if swapBack {
				swapAway := func() {
					check(t, s.RememberAccount(ctx, "p", "other", "b", func() bool { return true }))
					check(t, s.PrepareAccountReads(ctx, nil))
					for _, h := range holds {
						check(t, s.SeedAccountRead(ctx, h.ID))
					}
				}
				swapAway()
				read("p", 1, 6, true)
				var frozen bool
				check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a' AND frozen_at=?)", ms(at)).Scan(&frozen))
				if !frozen {
					t.Error("empty listing cleared the freeze on swap back")
				}
				swapAway()
			}
			read(tc.provider, tc.from, tc.to, tc.rotate)
			if swapBack && !route(1).SeenAt.Equal(clock.db) {
				t.Error("healthy listing lost its sighting")
			}
			if tc.confirm {
				check(t, (Service{Store: s}).ConfirmAccountLoss(ctx, Principal{Owner: true}, "a", setOf(t, s, "a")))
				for i := 1; i <= 6; i++ {
					want := i >= tc.from && i <= tc.to
					if (route(i).Status == RouteGone) != want {
						t.Fatalf("item %d status %s, want gone %t", i, route(i).Status, want)
					}
				}
				return
			}
			if route(1).Misses != 0 {
				t.Errorf("misses after recovery: %d", route(1).Misses)
			}
			read("p", 1, 1, false)
			if r := route(1); r.Status != RoutePresent || r.Misses != 1 {
				t.Fatal("first negative after recovery", r)
			}
			read("p", 1, 1, true)
			if route(1).Status != RouteGone {
				t.Fatal("first miss lost on rotation")
			}
		})
	}
}

// A definite answer counts independently. Omissions without one increase the
// outage count but cannot be marked gone.
func TestObservationExact(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		total, omitted, lookups int
		freeze, gone            bool
	}{
		{"single", 1, 1, 1, true, false}, // the account lists nothing
		{"aliases", 6, 3, 3, true, false},
		{"small below half", 6, 2, 2, false, true},
		{"quarter", 12, 3, 3, true, false},
		{"all seen", 6, 0, 0, false, false},
		{"unscheduled", 6, 1, 0, false, false},
		{"at budget", 65, 16, 16, false, true},
		{"past budget", 100, 17, 16, false, true},
		{"rotate", 17, 17, 16, false, true},
		{"past budget at threshold", 65, 17, 16, true, false},
		{"sighting during lookup", 1, 1, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			l := observed(nil)
			l.CanMiss = false
			var holds []Hold
			for i := 1; i <= tc.total; i++ {
				provider := "p"
				if tc.name == "aliases" && i == 3 {
					provider = "q"
				}
				id := fmt.Sprint(i)
				_, h := trackedCopy(t, s, i, provider, "a", id)
				holds = append(holds, h)
				if i > tc.omitted {
					l.Items[id] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
				}
				if tc.name == "aliases" && i == 1 {
					check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "q", AccountFP: "a", ItemID: id, Status: RoutePresent, Origin: OriginMatched, Selection: Selection{All: true}}))
				}
			}
			rounds := 2
			if tc.name == "rotate" {
				rounds = 3
			}
			negatives := map[string]int{}
			for round := range rounds {
				if tc.name == "rotate" {
					s = clock.store(db)
					clear(l.Items)
				}
				clock.db = clock.db.Add(accountInterval)
				start := must(s.StartRead(ctx, "p", "a"))
				asked := map[string]bool{}
				l.CheckMissing = func(id, hash string) RouteStatus {
					if asked[id] {
						t.Fatal("duplicate lookup", id)
					}
					asked[id] = true
					if tc.name == "rotate" && id != "17" {
						return RoutePresent
					}
					negatives[id]++
					if tc.name == "sighting during lookup" {
						r := must(s.AllRoutes(ctx, holds[0].ID))[0]
						r.SeenAt = clock.db
						check(t, s.PutRoute(ctx, r))
					}
					return RouteGone
				}
				if tc.name == "unscheduled" {
					check(t, s.RecordSightings(ctx, "p", "a", clock.db, l))
				} else {
					check(t, s.CompleteRead(ctx, start, l))
				}
				if tc.name == "rotate" && round == 1 {
					r := must(s.AllRoutes(ctx, holds[16].ID))[0]
					if negatives["17"] != 1 || r.Status != RoutePresent || r.Misses != 1 {
						t.Fatalf("after two rounds: item 17 checks=%d status=%s misses=%d", negatives["17"], r.Status, r.Misses)
					}
				}
				if len(asked) != tc.lookups {
					t.Fatalf("lookups %d, want %d", len(asked), tc.lookups)
				}
			}
			if tc.name == "rotate" && negatives["17"] != 2 {
				t.Fatal("missing second check for item 17")
			}
			var frozen bool
			check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen != tc.freeze {
				t.Fatalf("freeze=%v, want %v", frozen, tc.freeze)
			}
			for i, h := range holds {
				for _, r := range must(s.AllRoutes(ctx, h.ID)) {
					if (r.Status == RouteGone) != (tc.gone && negatives[r.ItemID] >= 2) || !tc.freeze && !tc.gone && r.Misses != 0 {
						t.Fatalf("item %d, status %s, misses %d", i+1, r.Status, r.Misses)
					}
				}
			}
		})
	}
}

// More missing copies than one reading may ask for are all reached over several
// readings. Those not asked yet stay as they are.
func TestObservationExactReachesAll(t *testing.T) {
	const total, missing = 100, 20
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	l := observed(nil)
	l.CanMiss = false
	for i := 1; i <= total; i++ {
		_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
		if i > missing {
			l.Items[fmt.Sprint(i)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
		}
	}
	asked := map[string]int{}
	l.CheckMissing = func(id, _ string) RouteStatus { asked[id]++; return RouteGone }
	for reading := 1; reading <= 3; reading++ {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
		for i := 1; i <= missing; i++ {
			id := fmt.Sprint(i)
			var misses int
			var status RouteStatus
			check(t, db.QueryRowContext(ctx, `SELECT misses,status FROM keep_routes WHERE item_id=?`, id).Scan(&misses, &status))
			if misses != min(asked[id], 2) || (status == RouteGone) != (asked[id] >= 2) {
				t.Errorf("reading %d: item %s asked %d times, %d misses, %s", reading, id, asked[id], misses, status)
			}
		}
	}
	var gone, frozen int
	check(t, db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_routes WHERE status='gone'),(SELECT COUNT(*) FROM keep_account_freezes)`).Scan(&gone, &frozen))
	if len(asked) != missing || gone != missing || frozen != 0 {
		t.Fatalf("%d items asked for, %d gone, %d frozen", len(asked), gone, frozen)
	}
}

// A freeze ends below the threshold, whether or not the missing item has an
// answer. After it, that item needs two fresh checks even when it was missing
// before the freeze.
func TestObservationExactRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer RouteStatus
	}{
		{"uncertain", ""},
		{"complete", RouteGone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			var holds []Hold
			for i := 1; i <= 4; i++ {
				_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
				holds = append(holds, h)
			}
			read := func(missing int, answer RouteStatus) {
				t.Helper()
				clock.db = clock.db.Add(accountInterval)
				l := observed(nil)
				l.CanMiss = false
				l.CheckMissing = func(id, hash string) RouteStatus { return answer }
				for i, h := range holds {
					if i >= missing {
						l.Items[fmt.Sprint(i+1)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
					}
				}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			read(3, RouteGone)
			read(3, RouteGone)
			read(1, tc.answer)
			var frozen bool
			check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen {
				t.Fatal("still frozen")
			}
			read(1, RouteGone)
			if r := must(s.AllRoutes(ctx, holds[0].ID))[0]; r.Misses != 1 || r.Status != RoutePresent {
				t.Fatal("lost on first new negative", r)
			}
			read(1, RouteGone)
			if r := must(s.AllRoutes(ctx, holds[0].ID))[0]; r.Status != RouteGone {
				t.Fatal("expected loss", r)
			}
		})
	}
}

// A surviving or unverified omission cannot hide another item's definite
// answer. It counts in an outage, and ends no freeze and holds none by itself.
func TestObservationMixedAnswers(t *testing.T) {
	for _, tc := range []struct {
		name               string
		special            int
		answer             RouteStatus
		missing            int
		frozen, wantFreeze bool
	}{
		{"present first", 1, RoutePresent, 2, false, false},
		{"present last", 2, RoutePresent, 2, false, false},
		{"partial response", 2, RoutePresent, 2, false, false},
		{"unknown first", 1, "", 2, false, false},
		{"unknown last", 2, "", 2, false, false},
		{"expired first", 1, RoutePending, 3, true, true},
		{"expired last", 3, RoutePending, 3, true, true},
		{"unknown below threshold", 1, "", 2, true, false},
		{"unknown at threshold", 3, "", 3, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			var holds []Hold
			for i := 1; i <= 6; i++ {
				_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
				holds = append(holds, h)
			}
			partial := tc.name == "partial response"
			read := func(missing int, seed bool) {
				t.Helper()
				clock.db = clock.db.Add(accountInterval)
				l := observed(nil)
				l.CanMiss = false
				for i, h := range holds {
					if i >= missing {
						l.Items[fmt.Sprint(i+1)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
					}
				}
				if !seed && tc.answer == RoutePending {
					hash := holds[tc.special-1].ContentKey
					l.Items["7"] = ListedCopy{Hash: hash}
					l.Uncertain = map[string]bool{hash: true}
				}
				l.StillAnswered = func() bool { return !partial }
				l.CheckMissing = func(id, hash string) RouteStatus {
					if !seed && id == fmt.Sprint(tc.special) {
						return tc.answer
					}
					return RouteGone
				}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			if tc.frozen {
				read(3, true)
				read(3, true)
			}
			read(tc.missing, false)
			read(tc.missing, false)
			var frozen bool
			check(t, db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp='a')").Scan(&frozen))
			if frozen != tc.wantFreeze {
				t.Errorf("frozen=%v, want %v", frozen, tc.wantFreeze)
			}
			for i, h := range holds[:tc.missing] {
				r := must(s.AllRoutes(ctx, h.ID))[0]
				wantGone := i+1 != tc.special && !tc.frozen && !tc.wantFreeze && !partial // after a freeze both begin again
				if (r.Status == RouteGone) != wantGone || i+1 == tc.special && tc.answer == RoutePresent && !r.SeenAt.Equal(clock.db) {
					t.Errorf("item %d: %s, seen %v, want gone=%v", i+1, r.Status, r.SeenAt, wantGone)
				}
			}
		})
	}
}
