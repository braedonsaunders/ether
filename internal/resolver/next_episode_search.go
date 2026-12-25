package resolver

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const nextEpisodeSearchTimeout = 20 * time.Second

// SearchNextEpisode spends an episode's one background search, for a viewer
// about to finish the one before it. The answer goes into the search cache;
// the caller resolves next again from there. It asks whom next may use, and
// reports whether it searched.
func (s *Service) SearchNextEpisode(ctx context.Context, next core.ResolveRequest) bool {
	title := next.Title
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
	req.Sources = s.sourcesFor(ctx, next)
	_, _, err := s.searchWithNumbering(ctx, &req, false)
	return err == nil
}
