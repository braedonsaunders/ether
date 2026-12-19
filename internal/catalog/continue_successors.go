package catalog

import (
	"context"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ContinueSuccessorRows uses the stored successor walk with one policy row
// per candidate. Only candidates whose availability depends on full metadata
// need it before selection. The caller hydrates selected partial rows.
func (c *Catalog) ContinueSuccessorRows(ctx context.Context, episodes []core.RatingKey, skipWatchedFor *int64, needsDetails func(core.Title) bool, partial map[core.RatingKey]bool) (map[core.RatingKey]*core.Title, error) {
	return c.nextStoredEpisodes(ctx, episodes, skipWatchedFor, func(ctx context.Context, keys []any) ([]core.Title, error) {
		items, err := c.readVisibilityRowFacts(ctx, keys, core.VisibilityFacts, true, true)
		if err != nil {
			return nil, err
		}
		if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
			return nil, err
		}
		var full []any
		out := items[:0]
		for _, item := range items {
			if needsDetails != nil && needsDetails(item) {
				full = append(full, int64(item.Key))
				continue
			}
			partial[item.Key] = true
			out = append(out, item)
		}
		if len(full) == 0 {
			return out, nil
		}
		details, err := c.storedSuccessorDetails(ctx, full)
		return append(out, details...), err
	})
}

// CompleteContinueSuccessors fills in the metadata of the selected candidates
// in their existing order. A title removed since selection is omitted.
func (c *Catalog) CompleteContinueSuccessors(ctx context.Context, items []core.Title, partial map[core.RatingKey]bool) ([]core.Title, error) {
	var keys []any
	for _, item := range items {
		if partial[item.Key] {
			keys = append(keys, int64(item.Key))
		}
	}
	if len(keys) == 0 {
		return items, nil
	}
	details, err := c.storedSuccessorDetails(ctx, keys)
	if err != nil {
		return nil, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(details))
	for _, item := range details {
		if c.visibleTitle(&item) {
			byKey[item.Key] = item
		}
	}
	out := items[:0]
	for _, item := range items {
		if partial[item.Key] {
			full, ok := byKey[item.Key]
			if !ok {
				continue
			}
			item = full
		}
		out = append(out, item)
	}
	return out, nil
}

func (c *Catalog) storedSuccessorDetails(ctx context.Context, keys []any) ([]core.Title, error) {
	in, args := c.jsonHydrationKeys(keys)
	return c.queryPagedTitles(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key IN (`+in+`)`, args...)
}

// storedSuccessorWindows reads the eight candidates the stored successor
// walk can consider from each anchor. The canonical window applies air-date
// admission after taking eight, while provider orders apply it before.
func (c *Catalog) storedSuccessorWindows(ctx context.Context, windows [][]any, uid *int64) (map[core.RatingKey][]core.RatingKey, error) {
	source := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]'),
		json_extract(value,'$[3]'),json_extract(value,'$[4]'),json_extract(value,'$[5]'),json_extract(value,'$[6]') FROM json_each(?)`
	array := "json_group_array"
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT),CAST(value->>2 AS INTEGER),
			CAST(value->>3 AS INTEGER),value->>4,value->>5,value->>6 FROM json_array_elements(CAST(? AS JSON))`
		array = "json_agg"
	}
	encoded, _ := json.Marshal(windows)
	now := c.now()
	args := []any{string(encoded), now.Unix(), now.UTC().Format(time.DateOnly)}
	watched := ""
	if uid != nil {
		watched = ` AND NOT EXISTS(SELECT 1 FROM state_watch w WHERE w.user_id=clock.uid
			AND w.rating_key=t.key AND ` + continueFinishedSQL("w") + ` LIMIT 1 OFFSET 0)`
		args = append(args, *uid)
	}
	user := "0"
	if uid != nil {
		user = "CAST(? AS BIGINT)"
	}
	query := `WITH anchors(anchor_key,show_key,season,episode,provider,order_kind,air_date) AS (` + source + `),
	clock(now_ts,today,uid) AS (SELECT CAST(? AS BIGINT),CAST(? AS TEXT),` + user + `)
	SELECT a.anchor_key, COALESCE(CASE WHEN a.provider='' THEN (
		SELECT CAST(` + array + `(key ORDER BY season,episode) AS TEXT) FROM (
			SELECT t.key,t.season,t.episode,t.adult,t.release_known,t.released_ts
			FROM catalog_titles t` + c.indexedBy("catalog_titles_show") + `
			WHERE t.type='episode' AND t.show_key=a.show_key AND t.season>0 AND t.key<5000000000000000
			  AND (t.season,t.episode)>(CASE WHEN a.season>0 THEN a.season ELSE 0 END, CASE WHEN a.season>0 THEN a.episode ELSE 0 END)
			  ` + watched + `
			ORDER BY t.season,t.episode LIMIT 8
		) candidates WHERE adult=0 AND release_known=1 AND released_ts<=clock.now_ts
	) ELSE (
		SELECT CAST(` + array + `(key ORDER BY season,episode) AS TEXT) FROM (
			SELECT t.key,e.season,e.episode
			FROM catalog_order_episodes e CROSS JOIN catalog_titles t
			LEFT JOIN catalog_title_overrides d ON d.key=e.episode_key AND d.field='releaseDate'
			LEFT JOIN catalog_order_episodes previous ON previous.show_key=e.show_key AND previous.provider=e.provider
			  AND previous.order_kind=e.order_kind AND previous.episode_key=a.anchor_key
			WHERE t.key=e.episode_key AND e.show_key=a.show_key AND e.provider=a.provider AND e.order_kind=a.order_kind
			  AND e.season>0 AND t.adult=0
			  AND ((e.provider<>'manual' AND d.key IS NULL AND e.air_date<>'' AND e.air_date<=clock.today)
			    OR ((e.provider='manual' OR d.key IS NOT NULL) AND t.release_known=1 AND t.released_ts<=clock.now_ts))
			  AND ((previous.episode_key IS NOT NULL AND (e.season,e.episode)>(previous.season,previous.episode))
			    OR (previous.episode_key IS NULL AND (a.season=0 OR e.air_date>a.air_date)))
			  ` + watched + `
			ORDER BY e.season,e.episode LIMIT 8
		) candidates
	) END, '[]') FROM anchors a CROSS JOIN clock`
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[core.RatingKey][]core.RatingKey, len(windows))
	for rows.Next() {
		var from core.RatingKey
		var raw []byte
		if err := rows.Scan(&from, &raw); err != nil {
			return nil, err
		}
		var candidates []core.RatingKey
		if err := json.Unmarshal(raw, &candidates); err != nil {
			return nil, err
		}
		out[from] = candidates
	}
	return out, rows.Err()
}
