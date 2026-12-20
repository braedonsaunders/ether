package viewerpolicy

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetryBoundedOnErrChanged(t *testing.T) {
	ctx := context.Background()
	attempts := 0
	if err := Retry(ctx, 3, func() error {
		attempts++
		if attempts < 3 {
			return ErrChanged
		}
		return nil
	}); err != nil || attempts != 3 {
		t.Fatalf("retry succeeded on attempt 3: err=%v attempts=%d", err, attempts)
	}
	attempts = 0
	if err := Retry(ctx, 3, func() error {
		attempts++
		return ErrChanged
	}); !errors.Is(err, ErrChanged) || attempts != 3 {
		t.Fatalf("exhausted retry: err=%v attempts=%d", err, attempts)
	}
	attempts = 0
	other := errors.New("other")
	if err := Retry(ctx, 3, func() error {
		attempts++
		return other
	}); !errors.Is(err, other) || attempts != 1 {
		t.Fatalf("non-ErrChanged retried: err=%v attempts=%d", err, attempts)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	attempts = 0
	if err := Retry(canceled, 3, func() error {
		attempts++
		return ErrChanged
	}); !errors.Is(err, ErrChanged) || attempts != 1 {
		t.Fatalf("canceled context retried: err=%v attempts=%d", err, attempts)
	}
	start := time.Now()
	if err := RetryDelay(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 2*time.Millisecond || elapsed > 200*time.Millisecond {
		t.Fatalf("retry jitter %v out of range", elapsed)
	}
}
