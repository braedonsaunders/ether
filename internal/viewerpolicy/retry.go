package viewerpolicy

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

// RetryAttempts is the bounded number of attempts for a fenced read that
// observes ErrChanged: the first read plus two retries.
const RetryAttempts = 3

// Retry runs fn up to attempts times while it reports ErrChanged. A fenced
// read rebuilds its snapshot from scratch, so each retry re-reads the epoch.
// Other errors end immediately.
func Retry(ctx context.Context, attempts int, fn func() error) error {
	if attempts < 1 {
		attempts = 1
	}
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if err = fn(); !errors.Is(err, ErrChanged) {
			return err
		}
		if attempt == attempts-1 || ctx.Err() != nil {
			return err
		}
		if wait := RetryDelay(ctx, attempt); wait != nil {
			return err
		}
	}
	return err
}

// RetryDelay sleeps a small jittered backoff before retry attempt+1 so two
// readers that saw the same bump do not retry in lockstep. It returns the
// context error when the caller's context ends first.
func RetryDelay(ctx context.Context, attempt int) error {
	delay := time.Duration(2+rand.IntN(7)) * time.Millisecond * time.Duration(attempt+1)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
