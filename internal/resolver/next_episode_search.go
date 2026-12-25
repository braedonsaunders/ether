package resolver

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const nextEpisodeSearchTimeout = 20 * time.Second

// SearchNextEpisode spends an episode's one background search, for a viewer
// about to finish the one before it. The answer goes into the search cache;
// the caller resolves again from there. It reports whether it searched.
func (s *Service) SearchNextEpisode(ctx context.Context, title *core.Title) bool {
	// While background searches are paused nobody would be asked. Keep the
	// episode's search for a later attempt.
	if title == nil || !title.IsReleased(s.now()) || s.speculativeBudgetPaused(ctx) {
		return false
	}
	ctx, ok := core.WithNextEpisodeSearch(ctx)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(core.WithoutOnDemandStreams(ctx), nextEpisodeSearchTimeout)
	defer cancel()
	req := s.searchRequest(ctx, title)
	_, _, err := s.searchWithNumbering(ctx, &req, false)
	return err == nil
}

// aimNextEpisode keeps the preparation of the next episode at what Play would
// choose. It asks for the episode's one search while a better copy than the known
// ones may exist, and takes no smaller picture when the best copy is out of its
// reach: Play would not start that one.
func (pass *resolvePass) aimNextEpisode() passAnswer {
	if !core.NextEpisodeDownload(pass.ctx) || pass.pin != nil || pass.titleChoice != nil || pass.showChoice != nil ||
		!core.IsAutoVersionSelector(pass.req.Prefer) {
		return nextStage
	}
	best := pass.candidates[0]
	selection, _ := core.PlaybackSourceDecision(pass.ctx)
	if (pass.searchErr != nil || pass.coverage.Incomplete()) && !best.localFirst &&
		!tallestAllowed(best, pass.req, pass.profile, selection.Options.MaxHeight) &&
		core.NextEpisodeAllowanceFrom(pass.ctx).SearchLeft() && !pass.s.speculativeBudgetPaused(pass.ctx) {
		pass.trace.Err = "a search comes first"
		return answered(nil, core.ErrNoCopyFound)
	}
	pass.candidates = slices.DeleteFunc(pass.candidates, func(c candidate) bool { return c.pictureTier() < best.pictureTier() })
	return nextStage
}
