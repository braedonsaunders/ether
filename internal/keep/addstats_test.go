package keep

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every settlement counts in one place: a charged dispatch is an add of
// its provider kind, a charged dispatch that closes with no bind a miss,
// and nothing else counts (a release, a wait, a second settlement of a
// settled row, an error).
func TestAddStatusSettlements(t *testing.T) {
	type step struct {
		at   time.Duration // the database time, after the authorization
		by   string        // "owner" (inline) or "leader"
		in   func(d Dispatch, at time.Time) Settlement
		fail bool // the settlement returns an error
		gone bool // the job is deleted first
	}
	receipt := func(r Receipt) func(Dispatch, time.Time) Settlement {
		return func(d Dispatch, _ time.Time) Settlement { return Settlement{DispatchID: d.ID, Receipt: r} }
	}
	reading := func(item ItemState, id string) func(Dispatch, time.Time) Settlement {
		return func(d Dispatch, at time.Time) Settlement {
			return Settlement{DispatchID: d.ID, Reading: complete(at, item, id)}
		}
	}
	bind := func(r Receipt, item string) func(Dispatch, time.Time) Settlement {
		return func(d Dispatch, at time.Time) Settlement {
			return Settlement{DispatchID: d.ID, Receipt: r, Reading: complete(at, ItemUsable, item), Publication: pubFor(d, item)}
		}
	}
	cases := []struct {
		name         string
		steps        []step
		adds, misses int64
	}{
		{"bind charged", []step{{by: "owner", in: bind(Receipt{Outcome: ReceiptReady, ItemID: "T1"}, "T1")}}, 1, 0},
		{"close charged", []step{{by: "owner", in: receipt(Receipt{Outcome: ReceiptRejected})}}, 1, 1},
		{"close of an earlier charge", []step{
			{by: "owner", in: receipt(Receipt{Outcome: ReceiptPending, ItemID: "T1"})},
			{at: 10 * time.Minute, by: "leader", in: reading(ItemAbsent, "")},
		}, 1, 1},
		{"bind of an earlier charge", []step{
			{by: "owner", in: receipt(Receipt{Outcome: ReceiptPending, ItemID: "T1"})},
			{at: 10 * time.Minute, by: "owner", in: bind(Receipt{}, "T1")},
		}, 1, 0},
		{"release", []step{{by: "owner", in: receipt(Receipt{Outcome: ReceiptUnsent})}}, 0, 0},
		{"wait", []step{{by: "owner", in: receipt(Receipt{Outcome: ReceiptUncertain})}}, 0, 0},
		// No job left to charge (an Unkeep): the close is neither.
		{"close with no job", []step{{at: 10 * time.Minute, by: "leader", in: reading(ItemAbsent, ""), gone: true}}, 0, 0},
		{"second settlement", []step{
			{by: "owner", in: receipt(Receipt{Outcome: ReceiptRejected})},
			{at: 10 * time.Minute, by: "leader", in: reading(ItemAbsent, ""), fail: true},
		}, 1, 1},
	}
	for i, c := range cases {
		for _, kind := range []string{"realdebrid", "torbox"} {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				s, db, clock := newTestStore(t)
				ctx := t.Context()
				j := runningJob(t, s, clock, int64(500+i))
				want := dispatchFor(j, fmt.Sprintf("acct-%d", i), hashA)
				want.ProviderKind = kind
				d := must(s.BeginDispatch(ctx, want))
				for _, st := range c.steps {
					clock.db = testEpoch.Add(st.at)
					if st.gone {
						_ = must(db.ExecContext(ctx, `DELETE FROM keep_jobs WHERE id=?`, j.ID))
					}
					by := leader
					if st.by == "owner" {
						by = inline(rerun(t, s, clock, j.ID))
					}
					_, err := s.SettleDispatch(ctx, by, st.in(d, clock.db), park)
					if (err != nil) != st.fail {
						t.Fatalf("settlement at %v: %v", st.at, err)
					}
				}
				got := s.AddStatus()
				if c.adds == 0 && c.misses == 0 {
					if len(got.Providers) != 0 {
						t.Fatalf("nothing settled, counted %+v", got.Providers)
					}
				} else if got.Providers[kind] != (AddCount{Adds: c.adds, Misses: c.misses}) || len(got.Providers) != 1 {
					t.Fatalf("counted %+v, want %s %d adds %d misses", got.Providers, kind, c.adds, c.misses)
				}
				// The add count is the jobs' charged sends.
				var charged int64
				check(t, db.QueryRowContext(ctx, `SELECT COALESCE(SUM(adds),0) FROM keep_jobs`).Scan(&charged))
				if charged != got.Providers[kind].Adds {
					t.Fatalf("jobs charged %d, counted %d", charged, got.Providers[kind].Adds)
				}
			})
		}
	}
}

// A settlement in a caller's transaction counts once that commits, at its
// Changed: one rolled back and made again counts once.
func TestAddStatusSettlementInCallerTx(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 700)
	want := dispatchFor(j, "acct-caller", hashA)
	want.ProviderKind = "torbox"
	d := must(s.BeginDispatch(ctx, want))
	settle := func() (*Store, *sql.Tx) {
		by := inline(rerun(t, s, clock, j.ID))
		tx := must(db.BeginTx(ctx, nil))
		v := s.WithTx(tx)
		if _, err := v.SettleDispatch(ctx, by, Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptRejected}}, park); err != nil {
			t.Fatal(err)
		}
		return v, tx
	}
	none := AddCount{}
	_, tx := settle()
	if got := s.AddStatus().Providers["torbox"]; got != none {
		t.Fatalf("counted before the commit: %+v", got)
	}
	check(t, tx.Rollback())
	v, tx := settle()
	check(t, tx.Commit())
	if got := s.AddStatus().Providers["torbox"]; got != none {
		t.Fatalf("counted before Changed: %+v", got)
	}
	v.Changed(ctx)
	v.Changed(ctx)
	if got := s.AddStatus().Providers["torbox"]; got != (AddCount{Adds: 1, Misses: 1}) {
		t.Fatalf("counted %+v, want one add and one miss", got)
	}
}

// A press is a job created and committed: counted after the commit of the
// store's own transaction, at Changed for a caller's, and never for a
// transaction rolled back or a job that already existed.
func TestAddStatusPresses(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	presses := func() int64 { return s.AddStatus().Presses }
	k := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow}, owner))
	base := presses()
	job := func(e int) Job { return Job{KeepID: k.ID, TitleKey: core.EpisodeKey(9, 1, e), Kind: JobAdd} }

	first := must(s.AddJob(ctx, job(1)))
	if presses() != base+1 {
		t.Fatalf("own transaction: %d presses, want %d", presses(), base+1)
	}
	if again := must(s.AddJob(ctx, job(1))); again.ID != first.ID || presses() != base+1 {
		t.Fatalf("an existing job counted: %d presses", presses())
	}

	// The store's transaction rolled back: nothing counts.
	boom := errors.New("rolled back")
	err := s.tx(ctx, func(tx *sql.Tx) error {
		must(s.WithTx(tx).AddJob(ctx, job(2)))
		return boom
	})
	if !errors.Is(err, boom) || presses() != base+1 {
		t.Fatalf("rolled back: %v, %d presses", err, presses())
	}
	// A failed commit is not counted either.
	s.commit = func(tx *sql.Tx) error { _ = tx.Rollback(); return boom }
	if _, err := s.AddJob(ctx, job(2)); !errors.Is(err, boom) || presses() != base+1 {
		t.Fatalf("failed commit: %v, %d presses", err, presses())
	}
	s.commit = nil

	// A view the store's own transaction made counts once, at the commit,
	// even when its Changed is called too.
	var inner *Store
	check(t, s.tx(ctx, func(tx *sql.Tx) error {
		inner = s.WithTx(tx)
		_, err := inner.AddJob(ctx, job(6))
		return err
	}))
	inner.Changed(ctx)
	if presses() != base+2 {
		t.Fatalf("own transaction through a view: %d presses, want %d", presses(), base+2)
	}
	base++

	// A caller's transaction counts at its Changed, after its commit.
	tx := must(db.BeginTx(ctx, nil))
	v := s.WithTx(tx)
	must(v.AddJob(ctx, job(3)))
	must(v.AddJob(ctx, job(4)))
	if presses() != base+1 {
		t.Fatal("a caller's press counted before its commit")
	}
	check(t, tx.Commit())
	v.Changed(ctx)
	v.Changed(ctx) // once only
	if presses() != base+3 {
		t.Fatalf("caller's transaction: %d presses, want %d", presses(), base+3)
	}
	tx = must(db.BeginTx(ctx, nil))
	must(s.WithTx(tx).AddJob(ctx, job(5)))
	check(t, tx.Rollback())
	if presses() != base+3 {
		t.Fatalf("caller's rollback counted: %d presses", presses())
	}
	// Every view shares the measures.
	if s.AsLeader("a", 1).AddStatus().Presses != presses() {
		t.Fatal("a leader view reads other measures")
	}
}

// A store not built by NewStore (an internal read helper) has no measures:
// reading or counting on it is a no-op, never a panic.
func TestAddStatusWithoutMeasures(t *testing.T) {
	var a *addStats
	a.pressed(1)
	a.settled("realdebrid", true, true)
	if got := (&Store{}).AddStatus(); got.Presses != 0 || got.Providers == nil || len(got.Providers) != 0 {
		t.Fatalf("%+v", got)
	}
}
