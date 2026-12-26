package core

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestProgressLimitCountsFromTheLastStoredPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := 0
		ctx, cancel := WithProgressLimit(t.Context(), 2*time.Minute, func(n int) { stored += n })
		defer cancel()
		inner, done := context.WithCancel(ctx)
		defer done()
		for range 10 {
			time.Sleep(90 * time.Second)
			NoteProgress(inner, 256)
		}
		if ctx.Err() != nil || stored != 2560 {
			t.Fatalf("%v, %d stored", ctx.Err(), stored)
		}
		// Waiting for a turn is no standstill.
		resume := PauseProgress(inner)
		time.Sleep(time.Hour)
		resume()
		time.Sleep(119 * time.Second)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("ended before its time")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if cause := context.Cause(inner); !errors.Is(cause, ErrNoProgress) || !errors.Is(cause, context.DeadlineExceeded) {
			t.Fatalf("ended by %v", cause)
		}
		NoteProgress(inner, 1)
		if stored != 2560 {
			t.Error("counted after its end")
		}
	})
	NoteProgress(t.Context(), 1)
	PauseProgress(t.Context())()
}
