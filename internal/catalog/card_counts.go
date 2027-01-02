package catalog

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/store"
)

// cardCountsAtOnce is how many series are counted in one read: few enough that what was
// read in time is kept, and that a slow disk gets through one.
const cardCountsAtOnce = 100

// loadCardCounts is loadAiredCounts for a list that waits for its counts until then. The
// series that were not counted by then are late: they are counted behind the page.
func (c *Catalog) loadCardCounts(ctx context.Context, until, now time.Time, keys []core.RatingKey) (airedResult, []core.RatingKey, error) {
	res := airedResult{seasons: make(map[airedSeasonID]seasonAired), shows: make(map[core.RatingKey]showAired)}
	wait, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	for len(keys) > 0 {
		if !time.Now().Before(until) {
			break
		}
		n := min(len(keys), cardCountsAtOnce)
		part, err := c.loadAiredCounts(wait, now, keys[:n], false)
		if err != nil {
			if wait.Err() != nil && ctx.Err() == nil {
				break
			}
			return res, nil, err
		}
		maps.Copy(res.seasons, part.seasons)
		maps.Copy(res.shows, part.shows)
		keys = keys[n:]
	}
	if len(keys) > 0 {
		if e := responseexpiry.From(ctx); e != nil {
			e.Limit(responseexpiry.Never)
		}
		c.countBehind(ctx, keys)
	}
	return res, keys, nil
}

// leaveCountsOut takes the counts off the late series. The stored ones contain episodes
// that nobody can play yet. Their date is the stored one of their latest episode, by which
// lists sort, or none.
func (c *Catalog) leaveCountsOut(ctx context.Context, now time.Time, items []*core.Title, late map[core.RatingKey]bool) error {
	if len(late) == 0 {
		return nil
	}
	dates := make(map[core.RatingKey]time.Time, len(late))
	keys := slices.Sorted(maps.Keys(late))
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), "SELECT key,show_added_ts FROM catalog_titles WHERE key IN ("+jsonIntegerRows(c.db)+")", ratingKeyJSON(keys))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var date int64
		if err := rows.Scan(&key, &date); err != nil {
			return err
		}
		if date != 0 && date <= now.Unix() {
			dates[key] = time.Unix(date, 0).UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range items {
		if t.Type == core.TypeShow && late[t.Key] {
			t.ChildCount, t.LeafCount, t.AddedAt, t.CountsLate = 0, 0, dates[t.Key], true
		}
	}
	return nil
}

func lateSet(shows []core.RatingKey) map[core.RatingKey]bool {
	late := make(map[core.RatingKey]bool, len(shows))
	for _, show := range shows {
		late[show] = true
	}
	return late
}

// withoutLateCounts reports whether a page may be kept: not one whose counts are late.
func withoutLateCounts(items []core.Title) bool {
	return !slices.ContainsFunc(items, func(t core.Title) bool { return t.CountsLate })
}

// lateCounts are the series that wait to be counted behind the pages that left them out.
type lateCounts struct {
	mu      sync.Mutex
	shows   []core.RatingKey
	waiting map[core.RatingKey]bool
	running bool
}

// countBehind counts series for the next opening, a few at a time and one after the other.
func (c *Catalog) countBehind(ctx context.Context, shows []core.RatingKey) {
	l := &c.lateCounts
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waiting == nil {
		l.waiting = map[core.RatingKey]bool{}
	}
	for _, show := range shows {
		// No more than are kept once they are counted.
		if !l.waiting[show] && len(l.shows) < showEpisodesKept {
			l.waiting[show] = true
			l.shows = append(l.shows, show)
		}
	}
	if l.running || len(l.shows) == 0 || !c.beginBackground() {
		return
	}
	l.running = true
	bg, stop := c.publicationLifecycleContext(ctx)
	bg = store.WithBackgroundDB(bg)
	go func() {
		defer c.background.Done()
		defer stop()
		for {
			l.mu.Lock()
			next := l.shows[:min(len(l.shows), cardCountsAtOnce)]
			if l.shows = l.shows[len(next):]; len(next) == 0 {
				l.shows, l.waiting, l.running = nil, nil, false
				l.mu.Unlock()
				return
			}
			l.mu.Unlock()
			facts, err := c.showEpisodeFacts(bg, c.now(), next, false)
			l.mu.Lock()
			for _, show := range next {
				delete(l.waiting, show)
			}
			// Nothing keeps them until the update of an older database has come that far.
			if bg.Err() != nil || err == nil && facts == nil {
				l.shows, l.waiting, l.running = nil, nil, false
				l.mu.Unlock()
				return
			}
			l.mu.Unlock()
			if err != nil {
				c.log.Warn("the seasons and episodes of series could not be counted", "series", len(next), "err", err)
			}
		}
	}()
}
