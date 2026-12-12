package newznab

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// capsRequest reads the caps carrier: the caller's context and background
// class. A caps fetch is never nested in another.
func capsRequest(ctx context.Context) (caller context.Context, background, caps bool) {
	if caller, ok := ctx.Value(capsRequestKey{true}).(context.Context); ok {
		return caller, true, true
	}
	caller, caps = ctx.Value(capsRequestKey{false}).(context.Context)
	return caller, false, caps
}

// indexerLane is the caller's lane at the indexer budgets: through a caps
// fetch, which is re-tagged caps, the lane of its caller.
func indexerLane(ctx context.Context) lane.Read {
	if caller, _, caps := capsRequest(ctx); caps {
		return lane.Of(caller)
	}
	return lane.Of(ctx)
}

// shadowed reports a yes/no answer a site already computed and returns it.
func shadowed(ctx context.Context, site lane.Site, a lane.Action, today bool) bool {
	lane.Shadow(site, indexerLane(ctx), a, lane.Indexer, lane.Bool(today))
	return today
}

// shadowBackground is backgroundSearch at a site, reported as the class it
// gives: foreground waits, background yields.
func shadowBackground(ctx context.Context, site lane.Site, a lane.Action) bool {
	background := backgroundSearch(ctx)
	today := lane.Waits
	if background {
		today = lane.Yields
	}
	lane.Shadow(site, indexerLane(ctx), a, lane.Indexer, today)
	return background
}

// liveSearchRefused reports the cached-answers-only decision.
func liveSearchRefused(ctx context.Context, cacheOnly bool) bool {
	r := indexerLane(ctx)
	r.CachedOnly = cacheOnly
	lane.Shadow(lane.SiteCacheOnly, r, lane.LiveSearch, lane.Indexer, lane.Bool(!cacheOnly))
	return cacheOnly
}

// grabPermitted is !backgroundSearch || SpeculativeGrabsAllowed; the grant
// is read only for background work, as before. The lane is read before
// that check, so a promotion between the two shows as a difference without
// the promoted mark.
func grabPermitted(ctx context.Context) bool {
	r := indexerLane(ctx)
	allowed := !backgroundSearch(ctx)
	if !allowed {
		r.Granted = core.SpeculativeGrabsAllowed(ctx)
		allowed = r.Granted
	}
	lane.Shadow(lane.SiteGrab, r, lane.Grab, lane.Indexer, lane.Bool(allowed))
	return allowed
}

// shareCell is the speculative share speculativeRoom holds a request to.
func shareCell(purpose, kind string) lane.Cell {
	switch purpose {
	case core.IndexerPurposeDetail:
		return lane.ShareDetail
	case core.IndexerPurposeWarmup:
		return lane.ShareWarm
	case core.IndexerPurposeAvailability:
		if kind == "grab" {
			return lane.ShareWarm
		}
	}
	return lane.ShareNone
}
