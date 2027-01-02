package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

type sashSeasonSnapshot struct {
	from, until time.Time
	seasons     []core.SashSeason
}

type sashSeasonRead struct {
	done    chan struct{}
	seasons []core.SashSeason
	err     error
}

type sashSeasonCache struct {
	mu     sync.Mutex
	kept   *lru.Cache[core.RatingKey, sashSeasonSnapshot]
	active map[core.RatingKey]*sashSeasonRead
}

const sashSeasonTTL = 10 * time.Minute

func newSashSeasonCache() *sashSeasonCache {
	return &sashSeasonCache{
		kept:   lru.New(lru.Options[core.RatingKey, sashSeasonSnapshot]{MaxEntries: 2000}),
		active: make(map[core.RatingKey]*sashSeasonRead),
	}
}

type sashSeasonLoader func(context.Context, []core.RatingKey, time.Time) (map[core.RatingKey][]core.SashSeason, error)

// SashSeasons returns read-only schedule facts. Badge dates may lag ten
// minutes so artwork reads can reuse the last successful page without SQL.
func (c *Catalog) SashSeasons(ctx context.Context, shows []core.RatingKey, now time.Time) (map[core.RatingKey][]core.SashSeason, error) {
	if len(shows) == 0 {
		return map[core.RatingKey][]core.SashSeason{}, nil
	}
	if c.sashSeasons == nil {
		return c.readSashSeasons(ctx, shows, now)
	}
	return c.sashSeasons.read(ctx, shows, now, c.readSashSeasons)
}

func (c *sashSeasonCache) read(ctx context.Context, shows []core.RatingKey, now time.Time, load sashSeasonLoader) (map[core.RatingKey][]core.SashSeason, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey][]core.SashSeason, len(shows))
	var missing []core.RatingKey
	var pending map[core.RatingKey]*sashSeasonRead
	c.mu.Lock()
	for _, show := range shows {
		if _, seen := out[show]; seen {
			continue
		}
		out[show] = nil
		entry, ok := c.kept.Get(show)
		if ok && !now.Before(entry.from) && now.Before(entry.until) {
			out[show] = entry.seasons
			continue
		}
		if pending == nil {
			pending = make(map[core.RatingKey]*sashSeasonRead)
		}
		running := c.active[show]
		if running == nil {
			missing = append(missing, show)
			running = &sashSeasonRead{done: make(chan struct{})}
			c.active[show] = running
		}
		pending[show] = running
	}
	c.mu.Unlock()
	if len(missing) > 0 {
		go c.load(context.WithoutCancel(ctx), missing, now, load)
	}
	var err error
	for show, running := range pending {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-running.done:
			out[show] = running.seasons
			if running.err != nil && err == nil {
				err = running.err
			}
		}
	}
	return out, err
}

func (c *sashSeasonCache) load(ctx context.Context, missing []core.RatingKey, now time.Time, load sashSeasonLoader) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var loaded map[core.RatingKey][]core.SashSeason
	var err error
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("catalog: badge schedule read panicked: %v", failure)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, show := range missing {
			running := c.active[show]
			running.err = err
			if err == nil {
				running.seasons = loaded[show]
				c.kept.Add(show, sashSeasonSnapshot{from: now, until: now.Add(sashSeasonTTL), seasons: running.seasons})
			}
			delete(c.active, show)
			close(running.done)
		}
	}()
	loaded, err = load(ctx, missing, now)
	if err == nil {
		err = ctx.Err()
	}
}

// Keep the wide episode walk on the existing covering index. Only season
// rows read child_count from the table. Undated announcements still count.
// Packed catalogue keys are unique by show, season and episode. Alternate
// orders may create allocated rows with those same coordinates, so ordinary
// shows count only packed episodes. Allocated shows use their aired layout,
// grouped by coordinate if multiple providers have supplied it.
func (c *Catalog) sashSeasonQuery(episodeHint, seasonHint string) string {
	return `WITH wanted(key) AS (` + jsonIntegerRows(c.db) + `),
		children AS (
			SELECT t.show_key, t.type, t.season, t.episode, 0 AS child_count,
				CASE WHEN t.release_known=1 THEN t.released_ts END AS air
			FROM catalog_titles t` + episodeHint + `
			WHERE t.show_key IN (SELECT key FROM wanted) AND t.season>0 AND t.adult=0 AND t.type='episode' AND t.episode>0
				AND t.key<5000000000000000
			UNION ALL
			SELECT o.show_key, 'episode', o.season, o.episode, 0,
				MAX(CASE WHEN t.release_known=1 THEN t.released_ts END)
			FROM catalog_order_episodes o JOIN catalog_titles t ON t.key=o.episode_key
			WHERE o.show_key IN (SELECT key FROM wanted WHERE key>=2900000000000000)
				AND o.order_kind='aired' AND o.season>0 AND o.episode>0 AND t.adult=0
			GROUP BY o.show_key,o.season,o.episode
			UNION ALL
			SELECT t.show_key, t.type, t.season, t.episode, t.child_count,
				CASE WHEN t.release_known=1 THEN t.released_ts END AS air
			FROM catalog_titles t` + seasonHint + `
			WHERE t.show_key IN (SELECT key FROM wanted) AND t.season>0 AND t.adult=0 AND t.type='season'
		)
		SELECT show_key, season, COALESCE(MAX(CASE WHEN type='season' THEN child_count END),0),
			SUM(CASE WHEN type='episode' THEN 1 ELSE 0 END),
			COALESCE(MIN(CASE WHEN type='episode' THEN episode END),0),
			COALESCE(MAX(CASE WHEN type='episode' THEN episode END),0),
			SUM(CASE WHEN type='episode' AND air<=? THEN 1 ELSE 0 END),
			COALESCE(MIN(CASE WHEN type='episode' AND episode=1 THEN air END),MIN(CASE WHEN type='season' THEN air END)),
			MAX(CASE WHEN type='episode' AND air<=? THEN air END),
			MIN(CASE WHEN type='episode' AND air>? THEN air END),
			MAX(CASE WHEN type='episode' AND episode>1 AND air<=? THEN air END),
			MIN(CASE WHEN type='episode' AND episode>1 AND air>? THEN air END)
		FROM children GROUP BY show_key, season ORDER BY show_key, season`
}

func (c *Catalog) readSashSeasons(ctx context.Context, shows []core.RatingKey, now time.Time) (map[core.RatingKey][]core.SashSeason, error) {
	out := make(map[core.RatingKey][]core.SashSeason, len(shows))
	reader := c.metadataReader(ctx)
	ts := now.Unix()
	args := []any{ratingKeyJSON(shows), ts, ts, ts, ts, ts}
	episodes, seasons := c.indexedBy(titleChildrenIndex), c.indexedBy("catalog_titles_show_seasons")
	rows, err := store.QueryRead(ctx, reader, c.sashSeasonQuery(episodes, seasons), args...)
	if (episodes != "" || seasons != "") && hintUnusable(err) {
		rows, err = store.QueryRead(ctx, reader, c.sashSeasonQuery("", ""), args...)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var s core.SashSeason
		var premiere, last, next, lastOther, nextOther sql.NullInt64
		if err := rows.Scan(&key, &s.Number, &s.Expected, &s.Episodes, &s.FirstNumber, &s.LastNumber,
			&s.Aired, &premiere, &last, &next, &lastOther, &nextOther); err != nil {
			return nil, err
		}
		s.Premiere, s.LastAired, s.Next = sashAirDate(premiere), sashAirDate(last), sashAirDate(next)
		s.LastNonPremiere, s.NextNonPremiere = sashAirDate(lastOther), sashAirDate(nextOther)
		out[key] = append(out[key], s)
	}
	return out, rows.Err()
}

func sashAirDate(ts sql.NullInt64) time.Time {
	if !ts.Valid {
		return time.Time{}
	}
	return time.Unix(ts.Int64, 0).UTC()
}

// SashHomeReleases preserves the type of each date. A combined home date or
// a verified local copy cannot tell us how a film was released.
func (c *Catalog) SashHomeReleases(ctx context.Context, movies []core.RatingKey) (map[core.RatingKey]core.SashHomeDates, error) {
	out := make(map[core.RatingKey]core.SashHomeDates, len(movies))
	if len(movies) == 0 {
		return out, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `WITH wanted(key) AS (`+jsonIntegerRows(c.db)+`)
		SELECT d.key, d.kind, MIN(d.released_ts)
		FROM wanted w JOIN catalog_home_release_dates d ON d.key=w.key
		WHERE d.kind IN (4,5,6) GROUP BY d.key,d.kind`, ratingKeyJSON(movies))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var kind int
		var ts int64
		if err := rows.Scan(&key, &kind, &ts); err != nil {
			return nil, err
		}
		d := out[key]
		switch kind {
		case 4:
			d.Digital = sashDate(ts)
		case 5:
			d.Physical = sashDate(ts)
		case 6:
			d.TV = sashDate(ts)
		}
		out[key] = d
	}
	return out, rows.Err()
}

// FirstBilled returns the first stored cast credit for each title on a page.
// Conflicting first credits leave the billing unknown.
func (c *Catalog) FirstBilled(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	out := make(map[core.RatingKey]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	query := keyedTitleRows(c.db, "t.key, cr.name",
		" JOIN catalog_credits cr ON cr.key=t.key AND cr.kind='cast' AND cr.ord=0", "")
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var name string
		if err := rows.Scan(&key, &name); err != nil {
			return out, err
		}
		if previous, exists := out[key]; exists && previous != name {
			name = ""
		}
		out[key] = name
	}
	return out, rows.Err()
}

func sashDate(ts int64) time.Time {
	if ts == 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0).UTC()
}
