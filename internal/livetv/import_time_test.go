package livetv

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A guide that takes hours to store is stored to its end. An import that stands ends,
// but no earlier than the time it had for reading.
func TestImportStoresForAsLongAsItMoves(t *testing.T) {
	for name, tc := range map[string]struct {
		read  time.Duration
		moves int // one every five minutes
		ends  time.Duration
	}{
		"a slow disk":              {read: 20 * time.Minute, moves: 24, ends: 150 * time.Minute},
		"it stands from the start": {read: 5 * time.Minute, ends: refreshBudget},
		"read in the last minute":  {read: 29 * time.Minute, ends: 39 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				time.Sleep(tc.read)
				ctx, moved, stop := storingTime(t.Context(), began, nil)
				defer stop()
				for range tc.moves {
					time.Sleep(5 * time.Minute)
					moved()
				}
				<-ctx.Done()
				if took := time.Since(began); took != tc.ends || !errors.Is(context.Cause(ctx), errImportStands) {
					t.Errorf("ended after %v: %v", took, context.Cause(ctx))
				}
			})
		})
	}
}

func TestLongImportKeepsItsLease(t *testing.T) {
	clock := &testClock{now: guideTestNow}
	s := testService(t, Options{Now: clock.Now})
	lease, err := s.acquireRefresh(t.Context(), "large")
	if err != nil {
		t.Fatal(err)
	}
	for at := 10 * time.Minute; at <= 2*time.Hour; at += 10 * time.Minute {
		clock.Set(guideTestNow.Add(at))
		if err := lease.keep(t.Context()); err != nil {
			t.Fatalf("after %v: %v", at, err)
		}
		if _, err := s.acquireRefresh(t.Context(), "large"); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("after %v another refresh began: %v", at, err)
		}
	}
	clock.Set(guideTestNow.Add(3 * time.Hour))
	other, err := (&Service{o: s.o}).acquireRefresh(t.Context(), "large")
	if err != nil {
		t.Fatalf("a lease nobody keeps: %v", err)
	}
	if err := lease.keep(t.Context()); !errors.Is(err, errSourceBusy) {
		t.Errorf("a lease that another refresh has: %v", err)
	}
	lease.release()
	if err := other.keep(t.Context()); err != nil {
		t.Errorf("the other lease went with the old one: %v", err)
	}
	other.release()
}
