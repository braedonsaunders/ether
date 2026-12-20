package core

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWithUsenetHealthTimeoutExcludesConnectionSetup(t *testing.T) {
	ctx, cancel := WithUsenetHealthTimeout(context.Background(), 60*time.Millisecond, nil)
	defer cancel()

	finish := BeginUsenetConnect(ctx)
	if _, hasDL := ctx.Deadline(); hasDL {
		t.Fatal("health deadline exposed while connection setup is active")
	}
	time.Sleep(100 * time.Millisecond)
	if err := ctx.Err(); err != nil {
		t.Fatalf("health deadline expired during connection setup: %v", err)
	}
	finish()

	dl, ok := ctx.Deadline()
	if !ok || time.Until(dl) <= 20*time.Millisecond {
		t.Fatalf("post-connect health deadline not preserved: ok=%v rem=%v", ok, time.Until(dl))
	}
	select {
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("ctx.Err() = %v, want DeadlineExceeded", ctx.Err())
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("health deadline did not expire after connection setup finished")
	}
}

func TestWithUsenetHealthTimeoutHonorsParentCancellationDuringConnect(t *testing.T) {
	parent, cancelParent := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelParent()

	ctx, cancel := WithUsenetHealthTimeout(parent, time.Second, nil)
	defer cancel()

	finish := BeginUsenetConnect(ctx)
	defer finish()

	select {
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("ctx.Err() = %v, want parent DeadlineExceeded", ctx.Err())
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("parent deadline did not cancel active connect wait")
	}
}
