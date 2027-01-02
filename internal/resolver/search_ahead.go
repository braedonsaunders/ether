package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const searchAheadTimeout = 20 * time.Second

// SearchAhead spends the one background search of a title that a viewer is
// likely to play next (core.PreparationAllowance). The answer goes into the
// search cache; the caller resolves next again from there. It asks whom next may
// use, and reports whether it searched.
func (s *Service) SearchAhead(ctx context.Context, next core.ResolveRequest) bool {
	title := next.Title
	allowance := core.PreparationAllowanceFrom(ctx)
	// While background searches are paused nobody would be asked. Keep the
	// title's search for a later attempt.
	if title == nil || allowance == nil || !title.IsReleased(s.now()) ||
		s.speculativeBudgetPaused(core.WithIndexerPurpose(ctx, allowance.Purpose())) {
		return false
	}
	ctx, ok := core.WithPreparationSearch(ctx)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(core.WithoutOnDemandStreams(ctx), searchAheadTimeout)
	defer cancel()
	req := s.searchRequest(ctx, title)
	req.Sources = s.sourcesFor(ctx, next)
	_, _, err := s.searchWithNumbering(ctx, &req, false)
	return err == nil
}

// aimPreparation keeps the preparation of a title at what Play would
// choose. It asks for the title's one search while a better copy than the known
// ones may exist, and takes no smaller picture when the best copy is out of its
// reach: Play would not start that one.
func (pass *resolvePass) aimPreparation() passAnswer {
	if !core.PreparationDownload(pass.ctx) || pass.pin != nil || pass.titleChoice != nil || pass.showChoice != nil ||
		!core.IsAutoVersionSelector(pass.req.Prefer) {
		return nextStage
	}
	best := pass.candidates[0]
	selection, _ := core.PlaybackSourceDecision(pass.ctx)
	if (pass.searchErr != nil || pass.coverage.Incomplete()) && !best.localFirst &&
		!tallestAllowed(best, pass.req, pass.profile, selection.Options.MaxHeight) &&
		core.PreparationAllowanceFrom(pass.ctx).SearchLeft() && !pass.s.speculativeBudgetPaused(pass.ctx) {
		pass.trace.Err = "a search comes first"
		return answered(nil, core.ErrNoCopyFound)
	}
	pass.candidates = slices.DeleteFunc(pass.candidates, func(c candidate) bool { return c.pictureTier() < best.pictureTier() })
	return nextStage
}
