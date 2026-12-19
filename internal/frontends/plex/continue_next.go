package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

func (s *Server) continueExperience(pr *Request) frontend.Continue {
	return s.continueExperienceForSection(pr, Section{})
}

func (s *Server) continueExperienceForSection(pr *Request, scope Section) frontend.Continue {
	batchOpts := frontend.EpisodeBatchOptions{Catalog: s.catalog(), State: s.state()}
	if s.episodeOrder() != nil {
		batchOpts.EpisodeOrder = s.episodeOrder()
	}
	batch := s.exp().NewEpisodeBatch(batchOpts)
	vis := frontend.Visibility{Policy: s.policy()}
	deckOpts := frontend.ContinueDeckOptions{
		LoadStoredHome: func(ctx context.Context, shows []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Title, map[frontend.RatingKey]frontend.WatchStatus, bool) {
			return s.loadHomeDeckEpisodes(ctx, pr, shows)
		},
		Load: func(ctx context.Context, shows []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
			titles := make([]frontend.Title, 0, len(shows))
			for _, show := range shows {
				titles = append(titles, frontend.Title{Key: show, Type: frontend.TypeShow})
			}
			return batch.Load(ctx, pr.User, titles, !s.viewerRestricted(pr.User))
		},
		Hydrate: func(ctx context.Context, keys []frontend.RatingKey) []frontend.Title {
			return s.getTitles(withStoredPolicy(ctx), keys)
		},
		Unavailable: func(ctx context.Context, t *frontend.Title) bool { return s.sameDayUnavailable(ctx, pr, t) },
		PrepareAvailability: func(ctx context.Context, titles []frontend.Title) func(*frontend.Title) bool {
			return s.sameDayUnavailableFunc(ctx, pr, titles)
		},
		Fallback: func(ctx context.Context, show frontend.RatingKey, eps []frontend.Title, prepared bool) (*frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
			var memo showEpisodes
			if prepared {
				memo = showEpisodes{show: {eps: eps}}
			}
			return s.showOnDeck(ctx, pr, show, memo)
		},
	}
	if order := s.episodeOrder(); order != nil {
		deckOpts.PrepareOrder = func(ctx context.Context, shows []frontend.RatingKey) context.Context {
			if !reqmemo.Active(ctx) {
				ctx = reqmemo.With(ctx)
			}
			ctx = reqmemo.WithPageSnapshot(ctx)
			// Grouped loads effective preferences (including specials) for
			// this batch and primes stored group layouts. The individual
			// order operation still applies each show's ordering rules.
			_, _ = order.Grouped(ctx, pr.User, shows)
			return ctx
		}
	}
	deckOpts.Order = func(ctx context.Context, show frontend.RatingKey, eps []frontend.Title) ([]frontend.Title, error) {
		if order := s.episodeOrder(); order != nil {
			var err error
			eps, err = order.OrderStoredGrandchildren(ctx, pr.User, show, eps)
			if err != nil {
				return nil, err
			}
		}
		return vis.Listed(frontend.WithCatalogViewer(ctx, pr.User), eps), nil
	}
	deck := s.exp().NewContinueDeck(deckOpts)
	opts := frontend.ContinueOptions{ShowOnDeck: deck.Select, PrepareShowOnDeck: deck.Prepare, State: s.state(), Now: s.now, FavoriteShows: s.favoriteShows(),
		Grandchildren: func(ctx context.Context, k frontend.RatingKey) ([]frontend.Title, error) {
			return s.metadataGrandchildren(frontend.WithNoContainerExpand(ctx), pr, k)
		},
		Unrestricted: func(u *frontend.Viewer) bool { return !s.viewerRestricted(u) },
		NextEpisode: func(ctx context.Context, k frontend.RatingKey) (*frontend.Title, error) {
			if local, ok := s.catalog().(frontend.ContinueEpisodesCatalog); ok {
				next, err := local.ContinueEpisodes(ctx, []frontend.RatingKey{k})
				if err != nil {
					return nil, err
				}
				if t := next[k]; t != nil {
					return t, nil
				}
				return nil, frontend.ErrNotFound
			}
			return s.catalog().NextEpisode(ctx, k)
		}, Visible: func(ctx context.Context, u *frontend.User, title *frontend.Title) bool {
			if title != nil && s.isExpKindKey(title.Key) {
				return s.canSeePluginTitle(ctx, u, title)
			}
			return s.visibleTitle(ctx, u, title)
		},
		PreloadRatings: func(ctx context.Context, viewer *frontend.User, items []frontend.Title) context.Context {
			// Keep inherited series policy with the selected candidates for this
			// request, even when the shared catalog cache changes generation.
			return s.withRatingBatch(s.withSeriesRows(ctx, viewer, items), viewer, items)
		},
		SameDayUnavailable: func(ctx context.Context, t *frontend.Title) bool { return s.sameDayUnavailable(ctx, pr, t) },
		PrepareAvailability: func(ctx context.Context, titles []frontend.Title) func(*frontend.Title) bool {
			return s.sameDayUnavailableFunc(ctx, pr, titles)
		},
		GetTitles: s.getTitles,
		OnError:   func(err error) { s.log.Warn("load in-progress", "err", err) }}
	if scope.ID != 0 {
		vis := s.sectionVisibility(s.ctx, scope)
		opts.Visible = func(ctx context.Context, u *frontend.User, t *frontend.Title) bool {
			return s.visibleTitleWith(ctx, vis, u, t)
		}
		opts.SectionAllowed = func(u *frontend.Viewer, t frontend.MediaType) bool {
			return titleInSectionType(t, scope.Type) && s.canSeeSection(u, scope.ID)
		}
	}
	// Checking a selected episode's visibility loads its parent series. Read
	// those parents together before walking the history candidates; otherwise
	// a cold cache hydrates each show's facts, counts and dates separately.
	// Continue preloads the parent batch before calling the deck loader.
	// Keep Get's normal freshness and policy checks after this stored preload.
	if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok {
		opts.PrefetchTitles = pre.PreloadStored
	}
	if s.discovery() != nil && s.discovery().Personal != nil {
		opts.Filter = s.discovery().Personal.FilterContinue
	}
	if s.episodeOrder() != nil {
		opts.EpisodeOrder = s.episodeOrder()
	}
	if local, ok := s.catalog().(frontend.ContinueEpisodesCatalog); ok {
		opts.NextEpisodes = local.ContinueEpisodes
	}
	opts.Filter = s.exp().ContinueFilter(opts.State, opts.Filter)
	return s.exp().NewContinue(opts)
}

// loadHomeDeckEpisodes prepares the ordered episode lists before the selector
// chooses among watched, resumable and available episodes.
func (s *Server) loadHomeDeckEpisodes(ctx context.Context, pr *Request, shows []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Title, map[frontend.RatingKey]frontend.WatchStatus, bool) {
	reader, ok := s.catalog().(frontend.HomeContinueEpisodeCatalog)
	if !ok || !buildingHomeScreen(ctx) {
		return nil, nil, false
	}
	ctx = reqmemo.WithPageSnapshot(ctx)
	episodes := make(map[frontend.RatingKey][]frontend.Title, len(shows))
	owned, err := s.homeOwnedEpisodes(ctx, pr, shows)
	if err != nil {
		return nil, nil, true
	}
	for show, rows := range owned {
		episodes[show] = rows
	}
	unowned := make([]frontend.RatingKey, 0, len(shows))
	for _, show := range shows {
		if _, found := owned[show]; !found {
			unowned = append(unowned, show)
		}
	}
	shows = unowned
	var grouped map[frontend.RatingKey]bool
	if order, ok := s.episodeOrder().(frontend.HomeEpisodeOrder); ok {
		var err error
		grouped, err = order.HomeGrouped(ctx, pr.User, shows)
		if err != nil {
			return nil, nil, true
		}
		var keys []frontend.RatingKey
		for show := range grouped {
			keys = append(keys, show)
		}
		groups, err := order.HomeGroups(ctx, pr.User, keys)
		if err != nil {
			return nil, nil, true
		}
		for show, group := range groups {
			episodes[show] = group.Episodes
		}
	}
	var remaining []frontend.RatingKey
	for _, show := range shows {
		if !grouped[show] {
			remaining = append(remaining, show)
		}
	}
	var canonical, projected []frontend.RatingKey
	for _, title := range s.getTitles(withStoredPolicy(ctx), remaining) {
		if viewerEpisodeOrder(&title) && !title.Key.Allocated() {
			canonical = append(canonical, title.Key)
		} else {
			projected = append(projected, title.Key)
		}
	}
	stored, err := reader.HomeGroupEpisodes(ctx, canonical)
	if err != nil {
		return nil, nil, true
	}
	for show, rows := range stored {
		episodes[show] = rows
	}
	if len(projected) > 0 {
		stored, err := reader.StoredGrandchildren(ctx, projected)
		if err != nil {
			return nil, nil, true
		}
		for show, rows := range stored {
			episodes[show] = rows
		}
	}
	var candidates []frontend.Title
	for _, rows := range episodes {
		candidates = append(candidates, rows...)
	}
	vis := frontend.Visibility{Policy: s.policy()}
	ctx = frontend.WithCatalogViewer(ctx, pr.User)
	allowed := make(map[frontend.RatingKey]bool, len(candidates))
	for _, title := range vis.Listed(ctx, candidates) {
		allowed[title.Key] = true
	}
	candidates = candidates[:0]
	for show, rows := range episodes {
		kept := make([]frontend.Title, 0, len(rows))
		for _, title := range rows {
			if allowed[title.Key] {
				kept = append(kept, title)
			}
		}
		episodes[show] = kept
		candidates = append(candidates, kept...)
	}
	return episodes, s.stateFor(ctx, pr, candidates), true
}
