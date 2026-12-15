package resolver

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const dailyShowTTL = 30 * 24 * time.Hour

type episodeNumbersByAirDate func(context.Context, core.RatingKey, core.EpisodeOrder) (map[string][]core.EpisodeNumber, error)

type dailyShowKey struct {
	show  core.RatingKey
	order core.EpisodeOrder
}

type dailyShowCache struct {
	mu    sync.Mutex
	shows *lru.Cache[dailyShowKey, time.Time]
}

func (c *dailyShowCache) known(req core.SearchRequest, now func() time.Time) bool {
	if now == nil || !req.CanSearchByAirDate() || req.ArrTitleKey == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shows == nil {
		return false
	}
	expires, ok := c.shows.Get(dailyShowKey{req.ArrTitleKey, req.EffectiveEpisodeOrder()})
	return ok && now().Before(expires)
}

// EpisodeDateIdentified reports whether search results established that this
// show's release numbering differs from its catalogue order.
func (s *Service) EpisodeDateIdentified(title *core.Title) bool {
	return title != nil && s.dailyShows.known(searchRequestFor(title), s.now)
}

func (c *dailyShowCache) observe(ctx context.Context, req core.SearchRequest, rows []core.Release, now func() time.Time, lookup episodeNumbersByAirDate) {
	if lookup == nil || now == nil || !req.CanSearchByAirDate() || req.ArrTitleKey == 0 || len(rows) < 2 || ctx.Err() != nil {
		return
	}
	// Count different dates and undated episode numbers once, even when
	// several uploads represent the same broadcast.
	dates := make(map[string][]core.EpisodeNumber)
	undated := make(map[core.EpisodeNumber]bool)
	for _, rel := range rows {
		info := rel.Info
		if info.FullSeason || info.Cour != 0 || len(info.AbsoluteEpisodes) != 0 ||
			len(info.Seasons) > 1 || len(info.Episodes) > 1 || !numberingTitleMatches(rel, req) ||
			!releaseparse.SeriesYearMatches(episodeSeriesYearFor(rel, nil, req), req.Year) {
			continue
		}
		var number core.EpisodeNumber
		if len(info.Episodes) == 1 {
			number.Episode = info.Episodes[0]
		}
		if len(info.Seasons) == 1 {
			number.Season = info.Seasons[0]
		}
		if _, dated := releaseparse.DailyEpisodeDate(info, req); dated {
			if !slices.Contains(dates[info.AirDate], number) {
				dates[info.AirDate] = append(dates[info.AirDate], number)
			}
		} else if number.Episode > 0 {
			undated[number] = true
		}
	}
	if len(dates) < 2 || len(dates) <= len(undated) {
		return
	}

	catalogue, err := lookup(ctx, req.ArrTitleKey, req.EffectiveEpisodeOrder())
	if err != nil {
		return
	}
	var disagreements, agreements int
	for day, released := range dates {
		expected := catalogue[day]
		// The requested episode supplies its own date if the local layout
		// has yet to include it.
		number := core.EpisodeNumber{Season: req.Season, Episode: req.Episode}
		if day == req.Released.UTC().Format(time.DateOnly) && !slices.Contains(expected, number) {
			expected = append(slices.Clone(expected), number)
		}
		matched, comparable := false, false
		for _, release := range released {
			if release.Season > 0 && release.Episode > 0 {
				comparable = true
				matched = matched || slices.Contains(expected, release)
			}
		}
		if matched {
			agreements++
		} else if comparable && len(expected) == 1 {
			disagreements++
		}
	}
	// A wrong number on a single day could be a bad release label. Days
	// shared by multiple catalogue episodes cannot establish disagreement.
	if disagreements < 2 || disagreements <= agreements {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shows == nil {
		c.shows = lru.New[dailyShowKey, time.Time](lru.Options[dailyShowKey, time.Time]{MaxEntries: 4096})
	}
	c.shows.Add(dailyShowKey{req.ArrTitleKey, req.EffectiveEpisodeOrder()}, now().Add(dailyShowTTL))
}
