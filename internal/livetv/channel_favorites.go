package livetv

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/favorites"
)

// ChannelFavorites are the channels a viewer starred, or that the owner marked in the
// console, until the viewer has changed their list (favorites.ChannelList).
func (s *Service) ChannelFavorites(ctx context.Context, viewer *core.User) (map[string]bool, error) {
	if viewer == nil || viewer.ID <= 0 {
		return nil, nil
	}
	ids, err := s.channelFavorites(ctx, viewer)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

func (s *Service) channelFavorites(ctx context.Context, viewer *core.User) ([]string, error) {
	return favorites.ChannelList(ctx, s.o.DB, s.o.WaitingLists, viewer.ID, func() ([]string, error) { return s.OwnerFavorites(ctx, viewer) })
}

// OwnerFavorites are the channels that the owner marked, in the order of the lineup, those
// that are closed to the viewer whatever is on left out.
func (s *Service) OwnerFavorites(ctx context.Context, viewer *core.User) ([]string, error) {
	channels, _, err := s.channelSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for i := range channels {
		if c := &channels[i]; c.Favorite && s.audienceAllowed(ctx, viewer, *c) {
			ids = append(ids, c.ID)
		}
	}
	return ids, nil
}
