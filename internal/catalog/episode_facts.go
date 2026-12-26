package catalog

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// EpisodeFacts reads from the stored series where it is made and when the season of
// an episode is out whole.
func (c *Catalog) EpisodeFacts(ctx context.Context, t *core.Title) (releasepolicy.EpisodeFacts, error) {
	var facts releasepolicy.EpisodeFacts
	show, err := c.StoredTitle(ctx, t.EpisodeShowKey())
	if errors.Is(err, core.ErrNotFound) {
		return facts, nil
	}
	if err != nil {
		return facts, err
	}
	facts.Countries = show.Countries
	layout, ok, err := c.CachedEpisodeLayout(ctx, show.Key)
	if err != nil || !ok {
		return facts, err
	}
	for _, ep := range layout.Episodes {
		if ep.Season != t.Season {
			continue
		}
		if ep.AirDate.IsZero() {
			facts.SeasonEnd = time.Time{} // an episode without a date is still to come
			break
		}
		if ep.AirDate.After(facts.SeasonEnd) {
			facts.SeasonEnd = ep.AirDate
		}
	}
	return facts, nil
}
