package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// trendRankMaxAge is how old the day's chart may be to be called today's.
	trendRankMaxAge = 36 * time.Hour
	// trendRankMemo is how long the ranks are kept in memory.
	trendRankMemo  = time.Minute
	trendRankRetry = 5 * time.Second
	trendRanks     = 100
)

type trendRankMap struct {
	ranks map[core.RatingKey]int
	until time.Time
	read  chan struct{}
}

// TrendRanks returns the places 1 to 100 of today's stored charts, films and
// shows apart. It waits for no provider. Where nothing else on the server
// keeps the charts, it has them fetched in the background, once a day.
func (c *Catalog) TrendRanks(ctx context.Context) map[core.RatingKey]int {
	if !c.TMDBConfigured() {
		return nil
	}
	c.trendRankMu.Lock()
	now := c.now()
	last := c.trendRank.ranks
	if now.Before(c.trendRank.until) {
		c.trendRankMu.Unlock()
		return last
	}
	if reading := c.trendRank.read; reading != nil {
		c.trendRankMu.Unlock()
		if last != nil {
			return last
		}
		select {
		case <-ctx.Done():
			return nil
		case <-reading:
			c.trendRankMu.Lock()
			defer c.trendRankMu.Unlock()
			return c.trendRank.ranks
		}
	}
	reading := make(chan struct{})
	c.trendRank.read = reading
	c.trendRankMu.Unlock()

	ranks, err := c.readTrendRanks(context.WithoutCancel(ctx), now)
	c.trendRankMu.Lock()
	defer c.trendRankMu.Unlock()
	if err != nil {
		c.trendRank = trendRankMap{ranks: last, until: c.now().Add(trendRankRetry)}
	} else {
		c.trendRank = trendRankMap{ranks: ranks, until: c.now().Add(trendRankMemo)}
	}
	close(reading)
	return c.trendRank.ranks
}

func (c *Catalog) readTrendRanks(ctx context.Context, now time.Time) (map[core.RatingKey]int, error) {
	const name = "trending_day"
	types := [...]core.MediaType{core.TypeMovie, core.TypeShow}
	var charts [len(types)]trendSnapshot
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for i, typ := range types {
		chart, err := c.readTrend(read, name, typ)
		if err != nil {
			return nil, err
		}
		charts[i] = chart
	}
	ranks := make(map[core.RatingKey]int, 2*trendRanks)
	for i, typ := range types {
		chart := charts[i]
		age := now.Sub(chart.fetched)
		if key := "chart:" + name + ":" + string(typ); age > 24*time.Hour && !c.refreshMissed(key) {
			_, _ = c.hydrateValue(core.WithoutLocalResponse(WithReadWaitBudget(ctx, hydrateBudget)), key, 0, func(ctx context.Context) (any, error) {
				return c.refreshTrend(ctx, name, typ)
			})
		}
		if age > trendRankMaxAge {
			continue
		}
		for i, item := range chart.items[:min(len(chart.items), trendRanks)] {
			ranks[item.Key] = i + 1
		}
	}
	return ranks, nil
}

// LeadMakers returns the first director of each film and the first creator of
// each show that has its credits stored.
func (c *Catalog) LeadMakers(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	out := make(map[core.RatingKey]string, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	query := keyedTitleRows(c.db, "t.key, cr.name, cr.ord, cr.person_tmdb",
		" JOIN catalog_credits cr ON cr.key=t.key AND (t.type='movie' AND cr.kind='director' OR t.type='show' AND cr.kind='crew' AND cr.role='Creator')", "")
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, ratingKeyJSON(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type place struct{ ord, person int64 }
	first := make(map[core.RatingKey]place, len(keys))
	for rows.Next() {
		var key core.RatingKey
		var name string
		var at place
		if err := rows.Scan(&key, &name, &at.ord, &at.person); err != nil {
			return nil, err
		}
		if best, ok := first[key]; !ok || at.ord < best.ord || at.ord == best.ord && at.person < best.person {
			first[key], out[key] = at, name
		}
	}
	return out, rows.Err()
}
