package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type homeLeafOrderKey struct{}

// preloadHomeShowOrders reads, in one batch, the episode orders of every
// show the shared-order shelves will count (the same selection
// applyHomeLeafCounts makes per shelf). Each shelf's tallies then find their
// shows' orders in the request memo, so the order and library reads stay one
// statement each however many shelves Home paints. Scoped local shelves keep
// their own reads: an owned source counts without episode orders.
func (s *Server) preloadHomeShowOrders(ctx context.Context, pr *Request, pages []hubRender, order *episodeOrderView) {
	if s.state() == nil || pr.User == nil {
		return
	}
	if _, owned := ownedLibrarySource(ctx); owned {
		return
	}
	if _, ok := s.catalog().(frontend.AiredEpisodeTallyReader); !ok {
		return
	}
	preloader, ok := s.catalog().(frontend.ShowOrderPreloader)
	if !ok {
		return
	}
	var shows []frontend.RatingKey
	seen := make(map[frontend.RatingKey]bool)
	for _, page := range pages {
		if !page.sharedOrder {
			continue
		}
		for i := range page.titles {
			title := &page.titles[i]
			show := titleShow(title)
			if (title.Type != frontend.TypeShow && title.Type != frontend.TypeSeason) || show == 0 || show.Kind() != frontend.KindShow || seen[show] || s.isExpKindKey(title.Key) {
				continue
			}
			if order != nil && order.grouped[show] {
				continue
			}
			seen[show] = true
			shows = append(shows, show)
		}
	}
	if len(shows) > 1 {
		preloader.PreloadShowOrders(ctx, shows)
	}
}

func (s *Server) applyHomeLeafCounts(ctx context.Context, pr *Request, items []model.Metadata, titles []frontend.Title) bool {
	reader, ok := s.catalog().(frontend.AiredEpisodeTallyReader)
	if !ok {
		return false
	}
	order, _ := ctx.Value(homeLeafOrderKey{}).(episodeOrderView)
	var shows []frontend.RatingKey
	seen := make(map[frontend.RatingKey]bool)
	for _, title := range titles {
		show := titleShow(&title)
		if (title.Type != frontend.TypeShow && title.Type != frontend.TypeSeason) || show == 0 || seen[show] || order.grouped[show] || s.isExpKindKey(title.Key) {
			continue
		}
		seen[show] = true
		shows = append(shows, show)
	}
	_, owned := ownedLibrarySource(ctx)
	var canonical map[frontend.RatingKey]frontend.AiredEpisodeTally
	if len(shows) > 0 {
		var err error
		source, owned := ownedLibrarySource(ctx)
		if scoped, ok := reader.(frontend.OwnedHomeEpisodeTallies); owned && ok {
			canonical, err = scoped.HomeOwnedEpisodeTallies(ctx, source, pr.User.ID, shows)
		} else {
			canonical, err = reader.AiredEpisodeTallies(ctx, pr.User.ID, shows, s.now(), nil)
		}
		if err != nil {
			responseexpiry.Note(ctx, s.now())
			s.log.WarnContext(ctx, "read Home episode counts", "err", err)
			return true
		}
	}
	byKey := make(map[string]*model.Metadata, len(items))
	for i := range items {
		byKey[items[i].RatingKey] = &items[i]
	}
	for _, title := range titles {
		md := byKey[title.Key.String()]
		show := titleShow(&title)
		var seasons map[int]frontend.EpisodeTally
		if group, ok := order.homeGroups[show]; ok && order.grouped[show] {
			seasons = group.Counts
		} else {
			seasons = canonical[show].Seasons
		}
		if md == nil || len(seasons) == 0 && !owned {
			continue
		}
		count := frontend.EpisodeTally{}
		switch title.Type {
		case frontend.TypeSeason:
			count = seasons[title.Season]
		case frontend.TypeShow:
			var children int
			for season, tally := range seasons {
				if season > 0 {
					children++
					count.Aired += tally.Aired
					count.Played += tally.Played
				}
			}
			if owned {
				md.ChildCount = model.Ptr(children)
			}
		default:
			continue
		}
		md.LeafCount, md.ViewedLeafCount = model.Ptr(count.Aired), model.Ptr(count.Played)
	}
	return true
}
