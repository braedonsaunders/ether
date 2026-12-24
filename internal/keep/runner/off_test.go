package runner

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Switched off, the leader starts no job and reads no account, whatever is
// due, and sleeps without a timer. Switching on wakes it, and it then does
// what was due.
func TestOffStartsNothing(t *testing.T) {
	h := newHarness(t)
	h.off.Store(true)
	read := 0
	h.rec = &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
		read++
		return debrid.Observation{}
	}}
	h.step = func(ctx context.Context, j keep.Job) Result {
		return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, cur keep.Job) error {
			return s.Publish(ctx, cur, keep.Hold{Protocol: "torrent", ContentKey: settleHash},
				keep.Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}},
				keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "f", FileSize: 1})
		}}
	}
	j := h.job(1, keep.Job{})
	h.start()
	h.idle()
	if h.visited(j.ID) != 0 {
		t.Fatal("a job ran")
	}
	second := h.job(2, keep.Job{}) // its own wake changes nothing
	h.idle()
	if h.visited(second.ID) != 0 {
		t.Fatal("a new job ran")
	}

	switchTo := func(off bool) {
		h.off.Store(off)
		h.s.Changed(t.Context())
	}
	switchTo(false)
	s := h.settle()
	if h.visited(j.ID) != 1 || h.visited(second.ID) != 1 || !s.armed {
		t.Fatalf("after switching on: %d and %d runs, %+v", h.visited(j.ID), h.visited(second.ID), s)
	}
	// The next reading of the account is six hours away. Off again, it is not
	// made, nor waited for.
	switchTo(true)
	h.idle()
	h.clock.add(24 * time.Hour)
	switchTo(true)
	s = h.idle()
	if read != 0 {
		t.Fatalf("%d readings while off", read)
	}
	h.quiet(s)
}

// Switched off, an open add is settled at its reading and the removals are
// worked, and no job runs. With nothing open any more the leader sleeps.
func TestOffSettlesWhatIsOpen(t *testing.T) {
	h := newHarness(t)
	h.off.Store(true)
	removal := h.now().Add(10 * time.Minute)
	f := &reconFake{clock: h.clock, answer: func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadComplete, Item: keep.ItemAbsent, At: now}}, nil
	}, pages: func(_ string, now time.Time) debrid.KeepRemovalPage {
		if now.Before(removal) {
			return debrid.KeepRemovalPage{NextAt: removal}
		}
		return debrid.KeepRemovalPage{Removed: 1}
	}}
	h.rec = f.reconcile()
	w := worker{store: h.s, node: "a"}
	j, d := claimedAdd(t, h.s, w, 1)
	uncertain := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
	check(t, w.run(t.Context(), j, stepFunc(func(context.Context, keep.Job) Result { return uncertain }), nil, nil))
	h.start()
	s := h.settle()
	for n := 0; s.armed; n++ {
		if n == 10 {
			t.Fatal("still not settled")
		}
		h.elapse(s)
		s = h.settle()
	}
	if open, _, _ := dispatchRow(t, h.db, d.ID); open {
		t.Error("the add is still open")
	}
	if h.now().Before(removal) {
		t.Error("the removal was not waited for")
	}
	if h.visited(j.ID) != 0 || !h.dueAt(j.ID).Valid {
		t.Errorf("the job ran %d times, due %v", h.visited(j.ID), h.dueAt(j.ID))
	}
	h.quiet(s)
}

// Switched off, an add whose item is found on the account is noted as such, and
// its account is not read again: only its job finishes it. Switching on reads
// it at once. When its title is let go meanwhile, no job is left, and the next
// reading closes it.
func TestOffLeavesAddToItsJob(t *testing.T) {
	for _, item := range []keep.ItemState{keep.ItemUsable, keep.ItemTransfer, keep.ItemSelect} {
		for _, unkeep := range []bool{false, true} {
			t.Run(fmt.Sprint(item, unkeep), func(t *testing.T) {
				h := newHarness(t)
				h.off.Store(true)
				f := &reconFake{clock: h.clock, answer: func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
					return keep.Settlement{Reading: keep.Reading{State: keep.ReadComplete, Item: item, ItemID: "T1", At: now}, Claim: ownClaim(d, "T1")}, nil
				}}
				h.rec = f.reconcile()
				w := worker{store: h.s, node: "a"}
				j, d := claimedAdd(t, h.s, w, 1)
				uncertain := Result{Settle: &keep.Settlement{DispatchID: d.ID, Receipt: keep.Receipt{Outcome: keep.ReceiptUncertain}}}
				check(t, w.run(t.Context(), j, stepFunc(func(context.Context, keep.Job) Result { return uncertain }), nil, nil))
				h.start()
				h.elapse(h.settle())
				h.idle()
				if open, _, charged := dispatchRow(t, h.db, d.ID); !open || !charged || h.visited(j.ID) != 0 {
					t.Fatalf("open %t, charged %t, the job ran %d times", open, charged, h.visited(j.ID))
				}
				h.clock.add(24 * time.Hour)
				f.calls()
				if unkeep {
					must(h.s.RemoveReason(t.Context(), j.KeepID, reason))
				} else {
					h.s.Changed(t.Context())
				}
				s := h.idle()
				open, _, _ := dispatchRow(t, h.db, d.ID)
				if n := matching(f.calls(), "evidence "+d.ID); open == unkeep || (n != 0) != unkeep {
					t.Fatalf("after a day: open %t, read %d times", open, n)
				}
				if !unkeep {
					h.off.Store(false)
					h.s.Changed(t.Context())
					s = h.settle()
					if n := matching(f.calls(), "evidence "+d.ID); n != 1 {
						t.Fatalf("switched on: read %d times", n)
					}
				}
				h.quiet(s)
			})
		}
	}
}

// Switched off, a lease another node left behind still runs out, so that its
// open add can be settled.
func TestOffRecoversLease(t *testing.T) {
	h := newHarness(t)
	h.off.Store(true)
	f := &reconFake{clock: h.clock, answer: func(d keep.Dispatch, now time.Time) (keep.Settlement, error) {
		return keep.Settlement{Reading: keep.Reading{State: keep.ReadComplete, Item: keep.ItemAbsent, At: now}}, nil
	}}
	h.rec = f.reconcile()
	j, d := claimedAdd(t, h.s, worker{store: h.s, node: "a"}, 1)
	must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET owner_node='gone'`))
	h.start()
	s := h.settle()
	if !s.armed || !s.deadline.Equal(must(h.view.Job(t.Context(), j.ID)).LeaseUntil) {
		t.Fatalf("%+v, want the end of the lease", s)
	}
	for n := 0; s.armed && n < 10; n++ {
		h.elapse(s)
		s = h.settle()
	}
	if open, _, _ := dispatchRow(t, h.db, d.ID); open || s.armed || h.visited(j.ID) != 0 {
		t.Fatalf("add open %t, %+v, the job ran %d times", open, s, h.visited(j.ID))
	}
	h.quiet(s)
}

// Switched off during a walk, the job that runs is finished and the next one
// is not started.
func TestOffDuringWalk(t *testing.T) {
	h := newHarness(t)
	var ran []int64
	h.step = func(_ context.Context, j keep.Job) Result {
		ran = append(ran, j.ID)
		if len(ran) == 1 {
			h.off.Store(true)
			h.s.Changed(t.Context())
		}
		return Result{Verdict: Matched}
	}
	first, second := h.job(1, keep.Job{}), h.job(2, keep.Job{})
	h.start()
	h.idle()
	if !slices.Equal(ran, []int64{first.ID}) || h.dueAt(first.ID).Valid || !h.dueAt(second.ID).Valid {
		t.Fatalf("ran %v, due %v and %v", ran, h.dueAt(first.ID), h.dueAt(second.ID))
	}
	h.off.Store(false)
	h.s.Changed(t.Context())
	s := h.idle()
	if !slices.Equal(ran, []int64{first.ID, second.ID}) {
		t.Fatalf("ran %v after switching on", ran)
	}
	h.quiet(s)
}
