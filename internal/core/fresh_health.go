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
