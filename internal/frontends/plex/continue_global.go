package plex

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// readGlobalContinueHub applies row membership to the existing bounded mixed
// resume and episode-anchor windows before cutting the Plex deck.
func (s *Server) readGlobalContinueHub(ctx context.Context, pr *Request, sec Section, ids []int, count int) hubSpec {
	hs := hubSpec{
		Hub: frontend.Hub{
			ID: "continueWatching", Context: "hub.continueWatching",
			Title: "Continue Watching", TitleMessage: rowtext.Label("Continue Watching"),
			Style: "hero", Promoted: true,
		},
		key: "/hubs/continueWatching/items", included: true, noPromoted: true, membershipChecked: true,
	}
	if ids != nil && len(ids) == 0 {
		return hs
	}
	ctx = withStoredPolicy(frontend.WithCatalogViewer(ctx, pr.User))
	ctx = context.WithValue(ctx, indexedContinueKey{}, struct{}{})
	items, state := s.continueExperience(pr).Row(frontend.WithMovieResumeCutoff(ctx, s.onDeckSince()), pr.User, "", 0)
	items = s.onDeckWindowed(items, state)
	vis := s.visibilityCtx(ctx)
	if sec.ID != 0 {
		if isKindSection(sec) && sec.PluginID == "" && isVideoSection(sec) {
			items, _ = s.scopedSectionMembers(ctx, sec, items)
		}
		ids = []int{sec.ID}
		vis = s.sectionVisibility(ctx, sec)
	}
	if ids != nil {
		items = s.continueDirectoryItems(ctx, items, ids)
	}
	if loader, ok := s.catalog().(frontend.RowFactsLoader); ok {
		items = loader.LoadRowFacts(ctx, items)
	}
	// Admission is batched over the candidates. Only the final page goes
	// through wire rendering, and the collection's own limit applies to
	// items that can be shown.
	ctx = s.withSeriesRows(ctx, pr.User, items)
	hs.Items = s.openableTitlesWith(ctx, vis, pr.User, items, false)
	if edits, ok := s.recommender().(frontend.HomeCollectionSource); ok && len(hs.Items) > 0 {
		presentedMovies := make(map[frontend.RatingKey]bool)
		for i := range hs.Items {
			item := &hs.Items[i]
			if base, published := s.kindSectionBaseForTitle(ctx, item); published && base == plexBaseMovie &&
				kindTypeForBase(base, string(item.Type), item) == string(frontend.TypeMovie) {
				presentedMovies[item.Key] = true
			}
		}
		editCtx := frontend.WithCollectionRowPresentedMovies(ctx, presentedMovies)
		hc := s.hubContext(pr, 0)
		hc.HomeScoped = isKindSection(sec) && isVideoSection(sec)
		hs.Hub = edits.ApplyEtherHubCollection(editCtx, pr.User, hc, hs.Hub)
	}
	count = min(count, plexOnDeckLimit)
	hs.More = count < plexOnDeckLimit && len(hs.Items) > count
	hs.Items = hs.Items[:min(len(hs.Items), count)]
	hs.state = state
	return hs
}

func (s *Server) continueDirectoryItems(ctx context.Context, items []frontend.Title, ids []int) []frontend.Title {
	sections := s.sectionsForTitles(ctx, items)
	return slices.DeleteFunc(items, func(item frontend.Title) bool {
		sec, ok := sections[item.Key]
		return !ok || !slices.Contains(ids, sec.ID)
	})
}
