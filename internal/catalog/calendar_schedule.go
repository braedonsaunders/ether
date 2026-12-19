package catalog

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// scheduledTitle carries the effective coordinates alongside the stored
// title. Hydration can supply display metadata without changing the schedule.
type scheduledTitle struct {
	title           core.Title
	air             int64
	season, episode int
	parent          core.RatingKey
	precise         int
}

func compareScheduledTitles(a, b scheduledTitle) int {
	if n := cmp.Compare(a.air, b.air); n != 0 {
		return n
	}
	return cmp.Compare(a.title.Key, b.title.Key)
}

func (c *Catalog) scheduleDateSQL(column string) string {
	if store.DialectOf(c.db) == store.Postgres {
		return "CAST(EXTRACT(EPOCH FROM CAST(NULLIF(" + column + ",'') AS DATE)) AS BIGINT)"
	}
	return "CAST(strftime('%s',NULLIF(" + column + ",'')) AS BIGINT)"
}

func (c *Catalog) calendarEpisodeScope(ctx context.Context, shows []core.RatingKey) (string, []any, error) {
	scope, args, err := c.currentEpisodeScope(ctx, shows)
	if err != nil {
		return "", nil, err
	}
	timestamp, precise := c.episodeDateSQL("o.provider", "e.air_date", "o.uses_layout=0")
	return scope + `, calendar_episodes AS (
		SELECT e.key,e.show_key,e.season,e.episode,e.season_key,` + timestamp + ` AS air_ts,` + precise + ` AS precise
		FROM scoped_episodes e
		JOIN chosen_orders o ON o.show_key=e.show_key
		JOIN catalog_titles t ON t.key=e.key` + episodeDateLockJoin + `
		LEFT JOIN catalog_episode_provider_air p ON p.key=e.key AND o.uses_layout=0
		WHERE e.season>0
	) `, args, nil
}

var scheduledEpisodesSQL = `SELECT ` + prefixedCols("t") + `,e.air_ts,e.season,e.episode,e.season_key,e.precise
	FROM calendar_episodes e CROSS JOIN catalog_titles t
	WHERE t.key=e.key AND t.adult=0`

func (c *Catalog) scheduledPremieresSQL(candidates string) string {
	// A season placeholder belongs to the selected order and is needed
	// only when that order has no dated first episode.
	return `SELECT ` + prefixedCols("t") + `,air.air_ts,air.season,0,air.show_key,0
	FROM (
		SELECT s.key,s.show_key,COALESCE(m.season,s.season) AS season,
		  CASE WHEN o.uses_layout=0 OR o.provider='manual' THEN CASE WHEN s.release_known=1 THEN s.released_ts END
		    ELSE ` + c.scheduleDateSQL("m.air_date") + ` END AS air_ts
		FROM chosen_orders o CROSS JOIN catalog_titles s
		LEFT JOIN catalog_order_manifest h ON h.show_key=o.show_key AND h.provider=o.provider AND h.order_kind=o.order_kind
		  AND h.account_scope=o.account_scope
		LEFT JOIN catalog_order_seasons m
		  ON o.uses_layout=1 AND m.show_key=h.show_key AND m.provider=h.provider
		  AND m.order_kind=h.order_kind AND m.season_key=s.key
		WHERE s.show_key=o.show_key AND s.type='season' AND COALESCE(m.season,s.season)>0
		AND (m.season_key IS NOT NULL OR (o.uses_layout=0 AND ` + canonicalSeason("s") + `))
	) air CROSS JOIN catalog_titles t
	WHERE t.key=air.key AND t.adult=0 AND air.air_ts IS NOT NULL ` + candidates + `
	AND NOT EXISTS (SELECT 1 FROM calendar_episodes e
		WHERE e.show_key=air.show_key AND e.season=air.season AND e.episode=1 AND e.air_ts IS NOT NULL
		LIMIT 1 OFFSET 0)`
}

func (c *Catalog) effectiveScheduleRows(ctx context.Context, query string, args ...any) ([]scheduledTitle, error) {
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scheduledTitle
	for rows.Next() {
		var row scheduledTitle
		title, err := scanTitle(rows, &row.air, &row.season, &row.episode, &row.parent, &row.precise)
		if err != nil {
			return nil, err
		}
		row.title = title.t
		out = append(out, row)
	}
	return out, rows.Err()
}

func (c *Catalog) scheduleEffectiveEntries(ctx context.Context, rows []scheduledTitle) ([]ScheduleEntry, error) {
	titles := make([]core.Title, len(rows))
	for i, row := range rows {
		titles[i] = row.title
	}
	return c.hydrateScheduleEntries(ctx, titles, rows)
}

func applyScheduleCoordinate(t *core.Title, row scheduledTitle) {
	t.Season, t.Episode, t.ParentKey = row.season, row.episode, row.parent
	t.Released = time.Unix(row.air, 0).UTC()
	if t.Type == core.TypeEpisode {
		t.EpisodeAirDate = t.Released
	}
}
