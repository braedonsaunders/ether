package catalog

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("catalog_latest_show_episode", "catalog")
	store.Register("catalog_latest_show_episode", 1, `CREATE INDEX catalog_latest_show_episode ON catalog_titles(show_key,released_ts DESC,key ASC) WHERE type='episode' AND adult=0 AND release_known=1;`)
	store.Register("catalog_latest_movie", 1, `CREATE INDEX catalog_titles_latest_movie ON catalog_titles(released_ts DESC,key ASC) WHERE type='movie' AND browsable=1 AND adult=0 AND release_known=1;`)
}

func scanAirKeys(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]core.RatingKey, []int64, error) {
	var keys []core.RatingKey
	var added []int64
	for rows.Next() {
		var key, aired int64
		if err := rows.Scan(&key, &aired); err != nil {
			return nil, nil, err
		}
		keys = append(keys, core.RatingKey(key))
		added = append(added, aired)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return keys, added, nil
}

// LatestGroupedBrowse selects the newest eligible episode of each visible
// show before applying the response limit. Both the global order and the
// per-show latest-episode seek use release indexes.
func (c *Catalog) LatestGroupedBrowse(ctx context.Context, f core.Filter, limit int) ([]core.Title, error) {
	now := c.now().Unix()
	f.KnownAddedDate = false // An aired episode is the date source for this feed.
	conditions, rootArgs, err := c.browseConditions(ctx, f, true, browseAllTiers, c.config(), now, false, f.IncludeKeys != nil, nil)
	if err != nil {
		return nil, err
	}
	conditions = append(conditions, "t.browsable=1 AND t.adult=0")
	if gate, gateArgs := c.showGateSQL("t", f, now); gate != "" {
		conditions = append(conditions, gate)
		rootArgs = append(rootArgs, gateArgs...)
	}
	rules, ruleArgs := c.browseViewerRules(ctx, f)
	conditions = append(conditions, rules...)
	rootArgs = append(rootArgs, ruleArgs...)
	leaf := "x.type='episode' AND x.adult=0 AND x.release_known=1 AND x.released_ts<=?"
	args := []any{now}
	if gate, gateArgs := episodeGateSQL("x", f, now); gate != "" {
		leaf += " AND " + gate
		args = append(args, gateArgs...)
	}
	if f.HiddenEpisodeSeq != 0 {
		leaf += " AND NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='episode' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=x.key)"
		args = append(args, f.HiddenEpisodeSeq, f.HiddenEpisodeSeq)
	}
	query := `SELECT e.show_key,e.released_ts FROM catalog_titles e` + c.indexedBy("catalog_titles_episode_release") + `
 WHERE e.type='episode' AND e.adult=0 AND e.release_known=1 AND e.show_key<>0 AND e.released_ts<=?
 AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=e.show_key AND ` + strings.Join(conditions, " AND ") + ` LIMIT 1 OFFSET 0)
 AND e.key=(SELECT x.key FROM catalog_titles x` + c.indexedBy("catalog_latest_show_episode") + `
 WHERE x.show_key=e.show_key AND ` + leaf + ` ORDER BY x.released_ts DESC,x.key ASC LIMIT 1)
 ORDER BY e.released_ts DESC,e.key ASC LIMIT ?`
	bind := append(append(append([]any{now}, rootArgs...), args...), limit)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, bind...)
	if err != nil {
		return nil, err
	}
	keys, dates, err := scanAirKeys(rows)
	rows.Close()
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	titles, err := c.CachedGetMany(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make([]core.Title, 0, len(keys))
	for i, key := range keys {
		if title, ok := titles[key]; ok {
			title.AddedAt = time.Unix(dates[i], 0).UTC()
			out = append(out, title)
		}
	}
	return out, nil
}
