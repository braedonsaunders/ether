package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) WatchOrderNext(ctx context.Context, viewer *core.Viewer, from core.RatingKey, mixed bool) (*core.Title, bool) {
	if s.d.WatchOrderChain != nil {
		titles, handled := s.WatchOrderHandoffs(ctx, viewer, from, mixed, 1)
		if len(titles) != 0 {
			return &titles[0], handled
		}
		return nil, handled
	}
	if viewer == nil || s.d.WatchOrderEdge == nil || s.d.CachedGet == nil ||
		(from.Kind() != core.KindEpisode && (!mixed || from.Kind() != core.KindMovie)) {
		return nil, false
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), viewer)
	key, handled, err := s.d.WatchOrderEdge(ctx, from)
	if err != nil || !handled {
		return nil, false
	}
	if !mixed && key.Kind() != core.KindEpisode {
		return nil, false
	}
	visible := func(key core.RatingKey) *core.Title {
		title, err := s.d.CachedGet(ctx, key)
		if err != nil || title == nil || title.Released.After(s.d.Now()) || !s.d.Visibility.Visible(ctx, viewer, title) {
			return nil
		}
		return title
	}
	if visible(from) == nil || key == 0 {
		return nil, true
	}
	if s.d.WatchOrderAvailable != nil {
		if known, available := s.d.WatchOrderAvailable(ctx, key); known && !available {
			return nil, true
		}
	}
	return visible(key), true
}

func (s *Service) WatchOrderHandoffs(ctx context.Context, viewer *core.Viewer, from core.RatingKey, mixed bool, limit int) ([]core.Title, bool) {
	if s.d.WatchOrderChain == nil {
		return frontend.WatchOrderHandoffs(ctx, singleWatchOrder{s}, viewer, from, mixed, limit)
	}
	if viewer == nil || s.d.CachedGet == nil || limit <= 0 ||
		(from.Kind() != core.KindEpisode && (!mixed || from.Kind() != core.KindMovie)) {
		return nil, false
	}
	ctx = core.WithCatalogViewer(core.WithPublishedMetadata(s.NoProviderWait(ctx)), viewer)
	chain, handled, err := s.d.WatchOrderChain(ctx, from, limit)
	if err != nil || !handled {
		return nil, false
	}
	if !mixed && (len(chain) < 2 || chain[1].Kind() != core.KindEpisode) {
		return nil, false
	}
	visible := func(key core.RatingKey) *core.Title {
		title, err := s.d.CachedGet(ctx, key)
		if err != nil || title == nil || title.Released.After(s.d.Now()) || !s.d.Visibility.Visible(ctx, viewer, title) {
			return nil
		}
		return title
	}
	if len(chain) < 2 || visible(from) == nil {
		return nil, true
	}
	out := make([]core.Title, 0, len(chain)-1)
	for _, key := range chain[1:] {
		if !mixed && key.Kind() != core.KindEpisode {
			break
		}
		if s.d.WatchOrderAvailable != nil {
			if known, available := s.d.WatchOrderAvailable(ctx, key); known && !available {
				break
			}
		}
		title := visible(key)
		if title == nil {
			break
		}
		out = append(out, *title)
	}
	return out, true
}

type singleWatchOrder struct{ service *Service }

func (s singleWatchOrder) WatchOrderNext(ctx context.Context, viewer *core.Viewer, from core.RatingKey, mixed bool) (*core.Title, bool) {
	return s.service.WatchOrderNext(ctx, viewer, from, mixed)
}
