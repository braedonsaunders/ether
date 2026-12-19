package app

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

func (a *App) publishPluginEpisodeOrders(ctx context.Context, links []core.IDs) {
	stored := make(map[core.IDs]bool, len(links))
	var shows []core.RatingKey
	for _, ids := range links {
		if stored[ids] {
			continue
		}
		stored[ids] = true
		var key core.RatingKey
		for _, ref := range []struct{ provider, id string }{
			{"tmdb", strconv.FormatInt(ids.TMDB, 10)},
			{"tvdb", strconv.FormatInt(ids.TVDB, 10)},
			{"imdb", ids.IMDB},
		} {
			if ref.id == "" || ref.id == "0" {
				continue
			}
			matches, err := a.catalog.KeysByProviderID(ctx, ref.provider, ref.id, []core.MediaType{core.TypeShow})
			if err != nil {
				a.log.WarnContext(ctx, "could not join plugin show link", "provider", ref.provider, "err", err)
				key = 0
				break
			}
			if len(matches) != 1 || (key != 0 && key != matches[0]) {
				key = 0
				break
			}
			key = matches[0]
		}
		shows = append(shows, key)
	}
	if err := a.catalog.QueueOrderPublication(ctx, shows...); err != nil {
		a.log.WarnContext(ctx, "could not queue plugin show order publication", "err", err)
	}
}
