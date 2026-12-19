package catalog

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ScheduledEpisodes is deliberately separate from Children/Get: discovery,
// autoplay, downloads and playback must never acquire future episodes through it.
func (c *Catalog) ScheduledEpisodes(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if !c.config().ShowUpcomingEpisodes || key.Kind() != core.KindSeason && key.Kind() != core.KindEpisode {
		return nil, core.ErrNotFound
	}
	if items, ok := c.exportSchedule(ctx, key); ok {
		return items, ctx.Err()
	}
	parent, show, order, err := c.orderForParent(ctx, key)
	if err != nil {
		return nil, err
	}
	if parent == nil || show == nil || show.Adult || parent.Adult {
		return nil, core.ErrNotFound
	}
	if key.Kind() == core.KindEpisode {
		active, err := c.IsPublishedChild(ctx, key)
		if err != nil || !active {
			return nil, err
		}
		if err := c.projectSingle(ctx, parent); err != nil {
			return nil, err
		}
		date := parent.EpisodeAirDate
		if !date.IsZero() && date.After(c.now()) {
			return []core.Title{*parent}, nil
		}
		return []core.Title{}, nil
	}
	if err := c.projectSingle(ctx, parent); err != nil {
		return nil, err
	}
	if !c.visibleTitle(parent) {
		return nil, core.ErrNotFound
	}

	if providerLayout(show, order) {
		season, err := c.orderSeasonByKey(ctx, show.Key, order, key)
		if errors.Is(err, core.ErrNotFound) {
			return []core.Title{}, nil
		}
		if err != nil {
			return nil, err
		}
		if season.Season <= 0 {
			return nil, core.ErrNotFound
		}
		page, err := c.orderedEpisodePage(ctx, show, order, season.Season, 0, scheduledSeasonLimit, true)
		return page.Items, err
	}
	if parent.Season <= 0 {
		return nil, core.ErrNotFound
	}
	out, err := c.scanTitleKeys(ctx, `SELECT `+titleCols+` FROM catalog_titles
 WHERE type='episode' AND show_key=? AND season=? AND `+canonicalEpisode("catalog_titles")+` AND `+canonicalSeasonMembership("catalog_titles")+`
 AND adult=0 AND released_ts>? ORDER BY episode LIMIT ?`, show.Key, parent.Season, c.now().Unix(), scheduledSeasonLimit)
	if err != nil {
		return nil, err
	}
	if err := c.hydrateSlice(ctx, out); err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

const scheduledSeasonLimit = 1000

// ScheduledSeasonBatch reads the stored future tail of the selected order in
// one query, irrespective of how many season headers the caller is rendering.
func (c *Catalog) ScheduledSeasonBatch(ctx context.Context, showKey core.RatingKey, keys []core.RatingKey) (map[core.RatingKey][]core.Title, bool, error) {
	out := make(map[core.RatingKey][]core.Title, len(keys))
	if !c.config().ShowUpcomingEpisodes || len(keys) == 0 {
		return out, true, nil
	}
	scope, args, err := c.currentEpisodeScope(ctx, []core.RatingKey{showKey})
	if err != nil {
		return nil, true, err
	}
	in, keysArgs := c.keyMembership("e.season_key", false, keys)
	now := c.now()
	args = append(append(args, keysArgs...), now.Unix(), now.UTC().Format(time.DateOnly), scheduledSeasonLimit)
	selected, err := c.scanTitleKeys(ctx, scope+`, scheduled AS (
 SELECT e.key,e.season,e.episode,ROW_NUMBER() OVER (PARTITION BY e.season_key ORDER BY e.episode) AS season_position
 FROM scoped_episodes e JOIN catalog_titles t ON t.key=e.key AND t.adult=0
 JOIN catalog_titles s ON s.key=e.season_key AND s.adult=0
 WHERE e.season>0 AND `+in+` AND `+scopedAirAfter+`
) SELECT `+prefixedCols("t")+` FROM scheduled p JOIN catalog_titles t ON t.key=p.key
 WHERE p.season_position<=? ORDER BY p.season,p.episode`, args...)
	if err != nil {
		return nil, false, err
	}
	if err := c.hydrateSlice(ctx, selected); err != nil {
		return nil, false, err
	}
	if err := c.ProjectEpisodeTitles(ctx, selected); err != nil {
		return nil, false, err
	}
	for _, title := range selected {
		key := title.ParentKey
		if key != 0 {
			out[key] = append(out[key], title)
		}
	}
	return out, true, nil
}

func (c *Catalog) refreshProviderSchedule(ctx context.Context, show *core.Title, order core.EpisodeOrder) error {
	seasons, err := c.ensureOrderManifest(ctx, show, order)
	if err != nil {
		return err
	}
	var newest []orderSeason
	for i := len(seasons) - 1; i >= 0 && len(newest) < 2; i-- {
		if seasons[i].Season > 0 {
			newest = append(newest, seasons[i])
		}
	}
	for i, season := range newest {
		if i > 0 {
			d := metadataDate(newest[0].AirDate)
			if !d.IsZero() && !d.After(c.now()) {
				break
			}
		}
		if err := c.ensureOrderSeason(ctx, show, order, season); err != nil {
			return err
		}
	}
	return nil
}
