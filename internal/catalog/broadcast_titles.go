package catalog

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// BroadcastTitles returns the titles of a series' episodes on the days around a
// request's.
func (c *Catalog) BroadcastTitles(ctx context.Context, req core.SearchRequest) map[core.EpisodeNumber]string {
	if req.Released.IsZero() || req.ArrTitleKey.Kind() != core.KindShow {
		return nil
	}
	layout, ok, err := c.CachedEpisodeLayout(ctx, req.ArrTitleKey)
	if err != nil || !ok {
		return nil
	}
	titles, err := c.episodesAround(ctx, layout, req.Released)
	if err != nil {
		return nil
	}
	out := make(map[core.EpisodeNumber]string, len(titles))
	for _, t := range titles {
		out[core.EpisodeNumber{Season: t.Season, Episode: t.Episode}] = t.Title
	}
	return out
}

func (c *Catalog) episodesAround(ctx context.Context, layout EpisodeLayout, date time.Time) ([]core.Title, error) {
	day := date.UTC().Truncate(24 * time.Hour)
	var coords []EpisodeCoordinate
	for _, ep := range layout.Episodes {
		if ep.Season > 0 && !ep.AirDate.Before(day.AddDate(0, 0, -1)) && ep.AirDate.Before(day.AddDate(0, 0, 2)) {
			coords = append(coords, ep)
		}
	}
	return c.releaseTitlesForCoordinates(ctx, layout, coords)
}

// guestCoordinates finds the episode of a daily broadcast by the guest or the title in
// its name: a show after midnight is listed a day later than its copies say. Without
// one the date decides, unless the episode of that date has a copy with another guest
// already.
func (c *Catalog) guestCoordinates(ctx context.Context, layout EpisodeLayout, byDate []EpisodeCoordinate, date time.Time, r core.Release) ([]EpisodeCoordinate, error) {
	words := releaseparse.BroadcastWords(r.Name)
	if len(words) == 0 {
		return byDate, nil
	}
	around, err := c.episodesAround(ctx, layout, date)
	if err != nil {
		return nil, err
	}
	var named []EpisodeCoordinate
	title := map[core.RatingKey]string{}
	for _, t := range around {
		title[t.Key] = t.Title
		if releaseparse.EpisodeNamed(t.Title, words) {
			named = append(named, layout.Episodes[slices.IndexFunc(layout.Episodes, func(ep EpisodeCoordinate) bool { return ep.Key == t.Key })])
		}
	}
	if len(named) == 1 {
		return named, nil
	}
	if len(named) > 1 || len(byDate) != 1 {
		return byDate, nil
	}
	taken, err := c.namedByGuest(ctx, byDate[0].Key, title[byDate[0].Key])
	if err != nil || taken {
		return nil, err
	}
	return byDate, nil
}

// namedByGuest reports an episode with a saved copy that names its guest.
func (c *Catalog) namedByGuest(ctx context.Context, episode core.RatingKey, title string) (bool, error) {
	if title == "" {
		return false, nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT name FROM availability_releases WHERE rating_key=? LIMIT 100`, int64(episode))
	if err != nil {
		return false, nil // a catalogue without the service that saves copies
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if releaseparse.EpisodeNamed(title, releaseparse.BroadcastWords(name)) {
			return true, nil
		}
	}
	return false, rows.Err()
}
