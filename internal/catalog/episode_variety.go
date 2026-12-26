package catalog

import (
	"context"
	"strconv"
	"strings"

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
	// An episode's key is made from its show's, so its own rows stand in one
	// range of each table. The order keeps PostgreSQL on the index: it takes a
	// range whose ends come from a row for a large part of the table. Keys that
	// were given out all stand above the others and few of them have own rows.
	const first, width = "2000000000000000", "10000000"
	var inRange, given []string
	for _, table := range []string{"catalog_keywords", "catalog_genres", "catalog_owner_tags"} {
		inRange = append(inRange, "EXISTS (SELECT 1 FROM "+table+" o WHERE o.key>=w.lo AND o.key<w.lo+"+width+" ORDER BY o.key LIMIT 1 OFFSET 0)")
		given = append(given, "SELECT key FROM "+table+" WHERE key>"+strconv.FormatInt(core.AllocatedEpisodeBase, 10))
	}
	// A show with a given-out key has another order anyway. A season number of
	// four digits doesn't fit into the range.
	rows, err := store.QueryRead(ctx, reader, `WITH asked(key) AS (`+wanted+`),
 wanted AS (SELECT key,CASE WHEN key>`+first+` AND key<`+first+`+100000000 THEN 2*`+first+`+(key-`+first+`)*`+width+` ELSE -`+width+` END AS lo FROM asked),
 given AS (SELECT (SELECT e.show_key FROM catalog_titles e WHERE e.key=o.key) AS show_key FROM (`+strings.Join(given, " UNION ")+`) o)
 SELECT w.key,s.content_rating_rank,COALESCE(r.content_rating,''),COALESCE(r.rating_rank,0),COALESCE(r.collection_name,''),
  CASE WHEN r.show_key IS NULL THEN 0 ELSE 1 END,
  CASE WHEN w.lo<0 OR `+strings.Join(inRange, " OR ")+` OR w.key IN (SELECT show_key FROM given)
   OR EXISTS (SELECT 1 FROM catalog_titles e`+c.indexedBy(titleChildrenIndex)+` WHERE e.show_key=w.key AND e.season>999 AND e.type='episode' LIMIT 1 OFFSET 0) THEN 1 ELSE 0 END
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
