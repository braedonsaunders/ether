package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// EpisodeVarieties tells, for each show, the different facts of its episodes that
// a viewer's limits read. A show is missing when the stored summary can't tell
// them all: an episode has a level, keyword, genre or tag of its own, or the show
// is listed in another order, with other dates.
func (c *Catalog) EpisodeVarieties(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.EpisodeVariety, error) {
	out := make(map[core.RatingKey][]core.EpisodeVariety, len(shows))
	if len(shows) == 0 {
		return out, nil
	}
	chosen, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return nil, err
	}
	reader := c.metadataReader(ctx)
	wanted, arg := store.IntegerKeyRows(store.DialectOf(reader), shows)
	// Few episodes have rows of their own there, and mostly none: read those
	// and not every episode of the shows.
	const own = " WHERE key>=4000000000000000"
	rows, err := store.QueryRead(ctx, reader, `WITH wanted(key) AS (`+wanted+`),
 own AS (SELECT DISTINCT e.show_key FROM (
  SELECT key FROM catalog_keywords`+own+` UNION ALL SELECT key FROM catalog_genres`+own+` UNION ALL SELECT key FROM catalog_owner_tags`+own+`
 ) o JOIN catalog_titles e ON e.key=o.key WHERE e.type='episode')
 SELECT w.key,s.content_rating_rank,COALESCE(r.content_rating,''),COALESCE(r.rating_rank,0),COALESCE(r.collection_name,''),
  CASE WHEN r.show_key IS NULL THEN 0 ELSE 1 END,CASE WHEN w.key IN (SELECT show_key FROM own) THEN 1 ELSE 0 END
 FROM wanted w JOIN catalog_titles s ON s.key=w.key LEFT JOIN catalog_show_episode_ratings r ON r.show_key=w.key AND r.known>0`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	untold := map[core.RatingKey]bool{}
	for rows.Next() {
		var show core.RatingKey
		var showRank, rank, stored, own int
		var v core.EpisodeVariety
		if err := rows.Scan(&show, &showRank, &v.ContentRating, &rank, &v.CollectionName, &stored, &own); err != nil {
			return nil, err
		}
		// The summary keeps the level, not where it comes from. An episode
		// without a rating has its show's.
		explained := rank == int(contentrating.LevelOf(v.ContentRating))
		if v.ContentRating == "" {
			explained = rank == 0 || rank == showRank
		}
		if own != 0 || stored != 0 && !explained || usesEpisodeLayout(chosen[show]) != 0 {
			untold[show] = true
			continue
		}
		if stored != 0 {
			out[show] = append(out[show], v)
		} else {
			out[show] = nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for show := range untold {
		delete(out, show)
	}
	return out, nil
}
