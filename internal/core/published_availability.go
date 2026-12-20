package core

import (
	"context"
	"time"
)

type publishedAvailabilityKey struct{}

// WithPublishedAvailability keeps a browse response on the same published
// availability evidence as its SQL page, including during DTO decoration.
func WithPublishedAvailability(ctx context.Context) context.Context {
	return context.WithValue(ctx, publishedAvailabilityKey{}, true)
}

func PublishedAvailability(ctx context.Context) bool {
	on, _ := ctx.Value(publishedAvailabilityKey{}).(bool)
	return on
}

// PublishedDiscoveryEvidence is the stored gate and home-release evidence for
// one key. Its consumer still applies the title's release dates and policy.
type PublishedDiscoveryEvidence struct {
	Admitted     bool
	HomeChecked  bool
	HomeReleased time.Time
	HomeObserved bool
}
