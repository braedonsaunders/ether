package core

import (
	"context"
	"sync"
	"time"
)

type cardCountsKey struct{}

type cardCounts struct {
	patience time.Duration
	deadline time.Time // of the request
	begin    sync.Once
	until    time.Time
}

// WithCardCounts marks a list whose cards may go out without their numbers of seasons
// and episodes: a list is never refused for a number that stands on its cards. It waits
// for them for patience at most, over all its parts, and leaves the page the last
// seconds of the request. Without a deadline nothing refuses the list.
func WithCardCounts(ctx context.Context, patience time.Duration) context.Context {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, cardCountsKey{}, &cardCounts{patience: patience, deadline: deadline})
}

// CardCountsUntil tells how long such a list waits for these numbers. It is false for a
// reader that needs them, and for work that outlives the request.
func CardCountsUntil(ctx context.Context) (time.Time, bool) {
	c, _ := ctx.Value(cardCountsKey{}).(*cardCounts)
	if c == nil {
		return time.Time{}, false
	}
	if deadline, ok := ctx.Deadline(); !ok || deadline.After(c.deadline) {
		return time.Time{}, false
	}
	c.begin.Do(func() { c.until = earlier(time.Now().Add(c.patience), c.deadline.Add(-4*time.Second)) })
	return c.until, true
}

// UnwatchedCountsUntil tells the same for the numbers of unwatched episodes, which are
// worked out after the others. They have a moment even if those took all the time.
func UnwatchedCountsUntil(ctx context.Context) (time.Time, bool) {
	until, ok := CardCountsUntil(ctx)
	if !ok {
		return until, false
	}
	if moment := time.Now().Add(time.Second); moment.After(until) {
		until = moment
	}
	return earlier(until, ctx.Value(cardCountsKey{}).(*cardCounts).deadline.Add(-3*time.Second)), true
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
