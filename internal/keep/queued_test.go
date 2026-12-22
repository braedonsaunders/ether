package keep

import (
	"testing"
	"time"
)

// A followed queue entry the provider drops is a miss: the dispatch closes
// with the add charged, the release is spent and the job goes on to its
// next candidate.
func TestQueuedEntryDropped(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	j := runningJob(t, s, clock, 900)
	want := dispatchFor(j, "acct-queue", hashA)
	want.ProviderKind, want.CachedOnly = "torbox", true
	d := must(s.BeginDispatch(ctx, want))
	if _, err := s.SettleDispatch(ctx, inline(rerun(t, s, clock, j.ID)), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, QueueID: "555"}}, park); err != nil {
		t.Fatal(err)
	}
	open := must(s.TitleDispatches(ctx, j.KeepID, j.TitleKey))
	if len(open) != 1 || open[0].QueueID != "555" || open[0].State != DispatchPending {
		t.Fatalf("not followed: %+v", open)
	}
	clock.db = testEpoch.Add(10 * time.Minute)
	if _, err := s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Reading: complete(clock.db, ItemAbsent, "")}, park); err != nil {
		t.Fatal(err)
	}
	if open := must(s.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 {
		t.Fatalf("still open: %+v", open)
	}
	got := must(s.Job(ctx, j.ID))
	if got.Adds != 1 || !Spent(got.Attempts, d.ReleaseID, "") {
		t.Fatalf("not a charged miss that moves on: adds %d, attempts %+v", got.Adds, got.Attempts)
	}
}
