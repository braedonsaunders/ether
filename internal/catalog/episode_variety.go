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
// them all: an episode has a level or tag of its own, or the show is listed in
// another order, with other dates. genres asks for own genres, too: they lie in a
// row for each episode, so only a viewer who blocks genres needs that read.
func (c *Catalog) EpisodeVarieties(ctx context.Context, shows []core.RatingKey, genres bool) (map[core.RatingKey]core.EpisodeVarieties, error) {
	out := make(map[core.RatingKey]core.EpisodeVarieties, len(shows))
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
	var given, own []string
	for _, source := range []struct {
		table, value string
		asked        bool
	}{{"catalog_keywords", "keyword", true}, {"catalog_genres", "genre", genres}, {"catalog_owner_tags", "", true}} {
		table, differs := source.table, ""
		if !source.asked {
			own = append(own, "0")
			continue
		}
		if source.value != "" {
			differs = " AND NOT EXISTS (SELECT 1 FROM " + table + " s WHERE s.key=w.key AND s." + source.value + "=o." + source.value + " LIMIT 1 OFFSET 0)"
		}
		// A show with a given-out key has another order anyway.
		given = append(given, "given_"+table+" AS (SELECT (SELECT e.show_key FROM catalog_titles e WHERE e.key=o.key) AS show_key FROM (SELECT DISTINCT key FROM "+
			table+" WHERE key>"+strconv.FormatInt(core.AllocatedEpisodeBase, 10)+") o)")
		own = append(own, "CASE WHEN EXISTS (SELECT 1 FROM "+table+" o WHERE o.key>=w.lo AND o.key<w.lo+"+width+differs+" ORDER BY o.key LIMIT 1 OFFSET 0)"+
			" OR w.key IN (SELECT show_key FROM given_"+table+") THEN 1 ELSE 0 END")
	}
	// A season number of four digits doesn't fit into the range.
	rows, err := store.QueryRead(ctx, reader, `WITH asked(key) AS (`+wanted+`),
 wanted AS (SELECT key,CASE WHEN key>`+first+` AND key<`+first+`+100000000 THEN 2*`+first+`+(key-`+first+`)*`+width+` ELSE -`+width+` END AS lo FROM asked),
 `+strings.Join(given, ",\n ")+`
 SELECT w.key,s.content_rating_rank,COALESCE(r.content_rating,''),COALESCE(r.rating_rank,0),COALESCE(r.collection_name,''),
  CASE WHEN r.show_key IS NULL THEN 0 ELSE 1 END,`+strings.Join(own, ",")+`,
  CASE WHEN w.lo<0 OR EXISTS (SELECT 1 FROM catalog_titles e`+c.indexedBy(titleChildrenIndex)+` WHERE e.show_key=w.key AND e.season>999 AND e.type='episode' LIMIT 1 OFFSET 0) THEN 1 ELSE 0 END
 FROM wanted w JOIN catalog_titles s ON s.key=w.key LEFT JOIN catalog_show_episode_ratings r ON r.show_key=w.key AND r.known>0`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	untold := map[core.RatingKey]bool{}
	for rows.Next() {
		var show core.RatingKey
		var showRank, rank, stored, ownKeywords, ownGenres, tags, unplaced int
		var v core.EpisodeVariety
		if err := rows.Scan(&show, &showRank, &v.ContentRating, &rank, &v.CollectionName, &stored, &ownKeywords, &ownGenres, &tags, &unplaced); err != nil {
			return nil, err
		}
		// The summary keeps the level, not where it comes from. An episode
		// without a rating has its show's.
		explained := rank == int(contentrating.LevelOf(v.ContentRating))
		if v.ContentRating == "" {
			explained = rank == 0 || rank == showRank
		}
		if tags != 0 || unplaced != 0 || stored != 0 && !explained || usesEpisodeLayout(chosen[show]) != 0 {
			untold[show] = true
			continue
		}
		told := out[show]
		told.OwnKeywords, told.OwnGenres = ownKeywords != 0, ownGenres != 0
		if stored != 0 {
			told.Kinds = append(told.Kinds, v)
		}
		out[show] = told
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for show := range untold {
		delete(out, show)
	}
	return out, nil
}
