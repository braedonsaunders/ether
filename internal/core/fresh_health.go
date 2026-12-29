package core

import (
	"context"
	"time"
)

type healthSinceKey struct{}

// WithHealthSince lets a passed check count only when it ran after t. A copy of the title
// that had passed one then turned out to be broken: posts of one film are often taken
// down together, and what was known of the others may be as old.
func WithHealthSince(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, healthSinceKey{}, t)
}

// HealthSince is the time given to WithHealthSince, zero when every kept answer counts.
func HealthSince(ctx context.Context) time.Time {
	t, _ := ctx.Value(healthSinceKey{}).(time.Time)
	return t
}

type silentCopyKey struct{}

// WithSilentCopy marks a Play of a title one copy of which lately sent nothing. A copy
// that is known to play then comes before better ones nobody has tried: each of those
// may cost the full wait. What is not known to play is opened before its full check.
func WithSilentCopy(ctx context.Context) context.Context {
	return context.WithValue(ctx, silentCopyKey{}, true)
}

// HasSilentCopy reports WithSilentCopy.
func HasSilentCopy(ctx context.Context) bool {
	silent, _ := ctx.Value(silentCopyKey{}).(bool)
	return silent
}
