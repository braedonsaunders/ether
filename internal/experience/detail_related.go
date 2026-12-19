package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// DetailRelated owns source authorization and title selection for detail
// shelves. Parent and availability checks during rendering retain their
// established dialect semantics; postplay uses its explicit selection policy.
type DetailRelated struct {
	Source     core.Recommender
	Visibility Visibility
	Get        func(context.Context, core.RatingKey) (*core.Title, error)
}

func (s DetailRelated) SourceVisible(ctx context.Context, viewer *core.User, key core.RatingKey) bool {
	ctx = core.WithCatalogViewer(ctx, viewer)
	switch key.Kind() {
	case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode:
	default:
		return true
	}
	title, err := s.Get(ctx, key)
	return err == nil && s.Visibility.Visible(ctx, viewer, title)
}
func (s DetailRelated) Rows(ctx context.Context, viewer *core.User, key core.RatingKey, count int) ([]core.Hub, error) {
	ctx, cancel := core.WithDetailEnrichment(ctx)
	defer cancel()
	return s.rows(ctx, viewer, key, count)
}

func (s DetailRelated) rows(ctx context.Context, viewer *core.User, key core.RatingKey, count int) ([]core.Hub, error) {
	if s.Source == nil {
		return nil, nil
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	hubs, err := s.Source.Related(ctx, viewer, key, count)
	if ctx.Err() != nil {
		return nil, nil
	}
	var regular, collections [][]core.Title
	for _, hub := range hubs {
		if core.IsDetailCollectionRow(hub.ID) {
			collections = append(collections, hub.Items)
		} else {
			regular = append(regular, hub.Items)
		}
	}
	s.Visibility.TitlesAllowedByRow(ctx, viewer, regular)
	s.Visibility.TitlesAllowedByRow(core.WithDetailCollectionPolicy(ctx), viewer, collections)
	out := make([]core.Hub, 0, len(hubs))
	for _, hub := range hubs {
		if core.IsDetailCollectionRow(hub.ID) {
			hub.Items, collections = collections[0], collections[1:]
		} else {
			hub.Items, regular = regular[0], regular[1:]
		}
		if len(hub.Items) > 0 {
			out = append(out, hub)
		}
	}
	return out, err
}
