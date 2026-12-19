package catalog

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// currentEpisodeScope limits both branches to the requested, indexed series.
// Canonical coordinates stay in their existing rows; provider coordinates are
// selected from their own order's primary key and preserve the same watch key.
func (c *Catalog) currentEpisodeScope(ctx context.Context, shows []core.RatingKey) (string, []any, error) {
	chosen, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return "", nil, err
	}
	return selectedEpisodeScope(store.DialectOf(c.metadataReader(ctx)), shows, chosen)
}

func selectedEpisodeScope(dialect store.Dialect, shows []core.RatingKey, chosen map[core.RatingKey]showOrder) (string, []any, error) {
	const inlineEpisodeScope = 50
	if len(shows) <= inlineEpisodeScope {
		sql, args := episodeScope(shows, chosen)
		return sql, args, nil
	}
	orders := make([][5]any, 0, len(shows))
	for _, show := range shows {
		choice := chosen[show]
		orders = append(orders, [5]any{show, choice.order.Source, choice.order.Kind, usesEpisodeLayout(choice), choice.scope})
	}
	encoded, err := json.Marshal(orders)
	if err != nil {
		return "", nil, err
	}
	selected := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),
		json_extract(value,'$[2]'),json_extract(value,'$[3]'),json_extract(value,'$[4]') FROM json_each(?)`
	if dialect == store.Postgres {
		selected = `SELECT CAST(value->>0 AS BIGINT),value->>1,value->>2,
			CAST(value->>3 AS BIGINT),value->>4 FROM json_array_elements(CAST(? AS JSON))`
	}
	return episodeScopeSQL(selected), []any{string(encoded)}, nil
}

func episodeScope(shows []core.RatingKey, chosen map[core.RatingKey]showOrder) (string, []any) {
	var args []any
	parts := make([]string, 0, len(shows))
	for _, show := range shows {
		choice := chosen[show]
		parts = append(parts, "(CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS BIGINT),CAST(? AS TEXT))")
		args = append(args, show, choice.order.Source, choice.order.Kind, usesEpisodeLayout(choice), choice.scope)
	}
	return episodeScopeSQL("VALUES " + strings.Join(parts, ",")), args
}

func usesEpisodeLayout(choice showOrder) int {
	if choice.title.Key != 0 && providerLayout(&choice.title, choice.order) {
		return 1
	}
	return 0
}

// A known canonical season list is authoritative, but old headerless
// mirrors still have valid episode rows.
func canonicalSeasonMembership(alias string) string {
	return `(EXISTS(SELECT 1 FROM catalog_titles s WHERE s.show_key=` + alias + `.show_key AND s.type='season' AND ` + canonicalSeason("s") + ` AND s.season=` + alias + `.season)
 OR (NOT EXISTS(SELECT 1 FROM catalog_order_manifest m WHERE m.show_key=` + alias + `.show_key AND m.provider='tmdb' AND m.order_kind='aired')
 AND (` + alias + `.season<=0 OR NOT EXISTS(SELECT 1 FROM catalog_titles s WHERE s.show_key=` + alias + `.show_key AND s.type='season' AND s.key<3900000000000000 AND s.season>0))))`
}

func episodeScopeSQL(selected string) string {
	// Keep chosen_orders on the outside of the canonical lookup on SQLite.
	return `WITH chosen_orders(show_key,provider,order_kind,uses_layout,account_scope) AS (` + selected + `),
 scoped_episodes(key,show_key,season,episode,season_key,air_ts,air_date,uses_layout) AS (
 SELECT e.episode_key,e.show_key,e.season,e.episode,s.season_key,t.released_ts,e.air_date,CASE WHEN d.key IS NOT NULL OR o.provider='manual' THEN 0 ELSE 1 END
 FROM chosen_orders o CROSS JOIN catalog_order_episodes e
 JOIN catalog_order_manifest m ON m.show_key=e.show_key AND m.provider=e.provider AND m.order_kind=e.order_kind AND m.account_scope=o.account_scope
 JOIN catalog_order_seasons s ON s.show_key=e.show_key AND s.provider=e.provider AND s.order_kind=e.order_kind AND s.season=e.season
 JOIN catalog_titles t ON t.key=e.episode_key
 LEFT JOIN catalog_title_overrides d ON d.key=e.episode_key AND d.field='releaseDate'
 WHERE o.uses_layout=1 AND e.show_key=o.show_key AND e.provider=o.provider AND e.order_kind=o.order_kind
 UNION ALL
 SELECT e.key,e.show_key,e.season,e.episode,
 3000000000000000+e.show_tmdb*10000+e.season,e.released_ts,'',0
 FROM chosen_orders o CROSS JOIN catalog_titles e
 WHERE o.uses_layout=0 AND e.show_key=o.show_key AND e.type='episode' AND ` + canonicalEpisode("e") + ` AND ` + canonicalSeasonMembership("e") + `
 ) `
}

// Read title rows by the keys emitted by the scope on SQLite.
const scopedEpisodeTitles = ` FROM scoped_episodes e CROSS JOIN catalog_titles t`

const scopedAired = `((e.uses_layout=0 AND e.air_ts<>0 AND e.air_ts<=?) OR (e.uses_layout=1 AND e.air_date<>'' AND e.air_date<=?))`
const scopedAirAfter = `((e.uses_layout=0 AND e.air_ts>?) OR (e.uses_layout=1 AND e.air_date>?))`
