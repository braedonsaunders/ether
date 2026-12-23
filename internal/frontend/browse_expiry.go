package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// BrowseClock shares the catalogue clock with the wire cache. Hosts without
// a supplied clock use wall time.
func (h Host) BrowseClock() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// TrackBrowseExpiry records the conservative deadline for a cache miss
// before reading the page. Readers can tighten it with scoped deadlines.
// A failed probe leaves the response usable but ineligible for caching.
func (h Host) TrackBrowseExpiry(ctx context.Context) (context.Context, *responseexpiry.Expiry, bool) {
	ctx, expiry := h.TrackScopedBrowseExpiry(ctx)
	if err := expiry.ApplyFallback(ctx); err != nil {
		expiry.Limit(h.BrowseClock())
		return ctx, expiry, false
	}
	return ctx, expiry, true
}

// TrackScopedBrowseExpiry defers the generic schedule until it is needed.
// The probe uses the start of the read so a transition during rendering
// cannot give an already-obsolete body a later deadline.
func (h Host) TrackScopedBrowseExpiry(ctx context.Context) (context.Context, *responseexpiry.Expiry) {
	if h.BrowseBoundary == nil {
		return responseexpiry.Track(ctx, nil)
	}
	now := h.BrowseClock()
	return responseexpiry.Track(ctx, func(ctx context.Context) (time.Time, error) {
		return h.BrowseBoundary(ctx, now)
	})
}
