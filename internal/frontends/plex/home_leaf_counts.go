package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type homeLeafOrderKey struct{}

func (s *Server) homeOwnedEpisodes(ctx context.Context, pr *Request, shows []frontend.RatingKey) (map[frontend.RatingKey][]frontend.Title, error) {
	if reader, ok := s.exp().(frontend.OwnedEpisodePageReader); ok {
		return reader.OwnedEpisodesPage(ctx, pr.User, shows)
	}
	return nil, nil
}

func (s *Server) applyHomeLeafCounts(ctx context.Context, pr *Request, items []model.Metadata, titles []frontend.Title) bool {
	reader, ok := s.catalog().(frontend.HomeGroupEpisodeCatalog)
	if !ok {
		return false
	}
	order, _ := ctx.Value(homeLeafOrderKey{}).(episodeOrderView)
	seen := make(map[frontend.RatingKey]bool)
	var shows, canonical []frontend.RatingKey
	var candidates []frontend.Title
	for _, title := range titles {
		show := titleShow(&title)
		if show == 0 || seen[show] {
			continue
		}
		seen[show] = true
		shows = append(shows, show)
	}
	owned, err := s.homeOwnedEpisodes(ctx, pr, shows)
	if err != nil {
		return true
	}
	for _, show := range shows {
		if episodes, found := owned[show]; found {
			candidates = append(candidates, episodes...)
		} else if order.grouped[show] {
			candidates = append(candidates, order.homeGroups[show].Episodes...)
		} else {
			canonical = append(canonical, show)
		}
	}
	if len(canonical) > 0 {
		episodes, err := reader.HomeGroupEpisodes(ctx, canonical)
		if err != nil {
			return true
		}
		for _, show := range canonical {
			candidates = append(candidates, episodes[show]...)
		}
	}
	// Admission and watch state read the whole episode set, including viewers
	// with inherited series ratings or discoverability rules.
	ctx = s.withSeriesRows(ctx, pr.User, candidates)
	visible := s.visibleTitles(ctx, pr.User, candidates)
	states := s.stateFor(ctx, pr, visible)
	type seasonKey struct {
		show   frontend.RatingKey
		number int
	}
	byShow := make(map[frontend.RatingKey]seasonLeafCount)
	bySeason := make(map[seasonKey]seasonLeafCount)
	regularSeasons := make(map[frontend.RatingKey]int)
	for _, ep := range visible {
		show := titleShow(&ep)
		watched := states[ep.Key].ViewCount > 0
		if ep.Season > 0 {
			count := byShow[show]
			count.aired++
			if watched {
				count.played++
			}
			byShow[show] = count
		}
		number := ep.Season
		if _, found := owned[show]; !found {
			if pos, ok := order.homeGroups[show].Positions[ep.Key]; ok {
				number = pos.Season
			}
		}
		key := seasonKey{show, number}
		count := bySeason[key]
		if number > 0 && count.aired == 0 {
			regularSeasons[show]++
		}
		count.aired++
		if watched {
			count.played++
		}
		bySeason[key] = count
	}
	byKey := make(map[string]*model.Metadata, len(items))
	for i := range items {
		byKey[items[i].RatingKey] = &items[i]
	}
	for _, title := range titles {
		item := byKey[title.Key.String()]
		if item == nil {
			continue
		}
		show := titleShow(&title)
		count := byShow[show]
		if title.Type == frontend.TypeSeason {
			count = bySeason[seasonKey{show, title.Season}]
		}
		if _, found := owned[show]; title.Type == frontend.TypeShow && found {
			item.LeafCount, item.ViewedLeafCount, item.ChildCount = model.Ptr(count.aired), model.Ptr(count.played), model.Ptr(regularSeasons[show])
		} else if count.aired > 0 {
			item.LeafCount, item.ViewedLeafCount = model.Ptr(count.aired), model.Ptr(count.played)
		}
	}
	return true
}
