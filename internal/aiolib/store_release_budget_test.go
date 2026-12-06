package aiolib

import (
	"context"
	"testing"
	"time"
)

func TestReleaseBudgetDeferred(t *testing.T) {
	s, c := newTestStore(t)
	ctx := context.Background()
	future := c.t.Add(6 * time.Hour).Unix()

	deferred := func(key int64, cause string) QueueItem {
		t.Helper()
		j, _, err := s.Enqueue(ctx, key, 0, 0, ReasonInitial, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimNext(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.Defer(ctx, j.ID, cause, future); err != nil {
			t.Fatal(err)
		}
		return j
	}
	j1 := deferred(201, "indexer background budget exhausted")
	j2 := deferred(202, "no ranked candidates from budgeted indexers")
	j3 := deferred(203, "connection reset by peer")

	n, err := s.ReleaseBudgetDeferred(ctx)
	if err != nil || n != 2 {
		t.Fatalf("ReleaseBudgetDeferred = %d, %v; want 2, nil", n, err)
	}
	for _, id := range []int64{j1.ID, j2.ID} {
		got, _ := s.GetQueueItem(ctx, id)
		if got.NotBefore != 0 || got.LastError != "" {
			t.Fatalf("job %d after release = %+v, want not_before=0 and empty last_error", id, got)
		}
	}
	got3, _ := s.GetQueueItem(ctx, j3.ID)
	if got3.NotBefore != future || got3.LastError != "connection reset by peer" {
		t.Fatalf("unrelated deferral should be untouched, got %+v", got3)
	}
}

func TestTryReserveBackgroundCappedUnlimitedRecordsWithoutRefusing(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		ok, err := s.TryReserveBackgroundCapped(ctx, "nab", 0, DefaultInteractiveReserve)
		if err != nil || !ok {
			t.Fatalf("reserve %d: ok=%v err=%v", i, ok, err)
		}
	}
	u, err := s.BudgetFor(ctx, "nab")
	if err != nil || u.BackgroundCalls != 5 {
		t.Fatalf("usage = %+v, %v; want 5 background calls", u, err)
	}
}
