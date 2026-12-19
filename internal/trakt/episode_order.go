package trakt

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

type watchEpisodeCatalog interface {
	MatchWatchEpisode(context.Context, core.RatingKey, catalog.WatchEpisode, bool) (core.RatingKey, error)
	WatchEpisodeTitle(context.Context, core.RatingKey) (*core.Title, error)
}

func (c *Client) episodeCatalogue() watchEpisodeCatalog {
	if cat, ok := c.progressCatalog.(watchEpisodeCatalog); ok {
		return cat
	}
	cat, _ := c.catalog.(watchEpisodeCatalog)
	return cat
}

func traktsEpisodeIDs(ids traktIDs) core.IDs {
	return core.IDs{TMDB: ids.TMDB, TVDB: ids.TVDB, IMDB: ids.IMDB}
}

func (c *Client) matchEpisode(ctx context.Context, show, episode traktIDs, season, number int, refresh bool) (core.RatingKey, error) {
	cat := c.episodeCatalogue()
	if cat == nil {
		return 0, nil
	}
	var key core.RatingKey
	if c.progressCatalog != nil {
		parent, err := c.progressTitle(ctx, show, core.TypeShow)
		if err != nil {
			return 0, err
		}
		if parent != nil {
			key = parent.Key
		}
	}
	if key == 0 && show.TMDB > 0 {
		key = core.ShowKey(show.TMDB)
	}
	if key == 0 {
		return 0, nil
	}
	matched, err := cat.MatchWatchEpisode(ctx, key, catalog.WatchEpisode{
		IDs:    traktsEpisodeIDs(episode),
		Number: core.EpisodeNumber{Season: season, Episode: number},
		// Trakt's ordinary season numbering is only a fallback on the
		// default aired mirror, never on a selected alternate layout.
		Order: core.EpisodeOrder{Source: core.MetadataTMDB, Kind: core.OrderAired},
	}, refresh)
	if errors.Is(err, catalog.ErrWatchIdentityConflict) || errors.Is(err, catalog.ErrWatchIdentityAmbiguous) ||
		errors.Is(err, catalog.ErrWatchIdentityUnverified) {
		return 0, nil
	}
	return matched, err
}

func (c *Client) progressEpisode(ctx context.Context, item progressItem, refresh bool) (*core.Title, error) {
	if c.episodeCatalogue() == nil {
		return nil, nil
	}
	// Resume/watch changes still require episode IDs. A history-only
	// observation can use the default aired coordinate when IDs are absent.
	if traktsEpisodeIDs(item.Episode.IDs) == (core.IDs{}) {
		return nil, nil
	}
	key, err := c.matchEpisode(ctx, item.Show.IDs, item.Episode.IDs, item.Episode.Season, item.Episode.Number, refresh)
	if err != nil || key == 0 {
		return nil, err
	}
	title, err := c.progressCatalog.StoredTitle(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		err = nil
	}
	return title, err
}
