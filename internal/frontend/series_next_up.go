package frontend

import (
	"context"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SeriesNextUpLimit is the indexed window for one series' next-up listing.
// The lookup is keyed by the series, never the library.
const SeriesNextUpLimit = 1000

// SeriesNextUpQuery is the bounded children request for one series' episodes.
func SeriesNextUpQuery() ItemQuery {
	return ItemQuery{Recursive: true, Types: []MediaType{core.TypeEpisode}, Limit: SeriesNextUpLimit}
}

// SeriesNextUp selects that series' next regular episode. Specials are skipped.
// When resumable, an in-progress episode wins; otherwise the first unwatched
// episode after the last completed one is returned, or S1E1 when none are watched.
// Episodes of any other series are ignored.
func SeriesNextUp(eps []Title, st map[RatingKey]WatchStatus, series RatingKey, resumable bool, unavailable func(*Title) bool) *Title {
	return SelectNextEpisode(regularSeriesEpisodes(eps, series), st, resumable, unavailable)
}

// SelectNextEpisode selects from episodes in the viewer's order. It resumes
// the most recently viewed unfinished episode, or starts after the most
// recently completed one.
func SelectNextEpisode(eps []Title, st map[RatingKey]WatchStatus, resumable bool, unavailable func(*Title) bool) *Title {
	lastWatched, resume := -1, -1
	for i, e := range eps {
		ws := st[e.Key]
		if ws.ContinueFinished() {
			if lastWatched < 0 || !ws.LastViewedAt.Before(st[eps[lastWatched].Key].LastViewedAt) {
				lastWatched = i
			}
		} else if resumable && ws.ViewOffset > 0 && (resume < 0 || ws.LastViewedAt.After(st[eps[resume].Key].LastViewedAt)) {
			resume = i
		}
	}
	if resume >= 0 {
		return &eps[resume]
	}
	for i := lastWatched + 1; i < len(eps); i++ {
		ep := &eps[i]
		if ep.Season > 0 && ep.Episode > 0 && !st[ep.Key].ContinueFinished() && (unavailable == nil || !unavailable(ep)) {
			return ep
		}
	}
	return nil
}

// LoadSeriesNextUp loads one series' episodes through exp.Children and selects
// the next episode. Children is invoked only with that series key.
func LoadSeriesNextUp(ctx context.Context, exp Experience, viewer *Viewer, device Device, series RatingKey, resumable bool) (*Title, error) {
	return loadSeriesNextUp(ctx, exp, viewer, device, series, resumable, false, false)
}

// LoadSeriesNextUpWithOrder allows a film after the latest completed episode.
func LoadSeriesNextUpWithOrder(ctx context.Context, exp Experience, viewer *Viewer, device Device, series RatingKey, resumable, mixed bool) (*Title, error) {
	return loadSeriesNextUp(ctx, exp, viewer, device, series, resumable, true, mixed)
}

func loadSeriesNextUp(ctx context.Context, exp Experience, viewer *Viewer, device Device, series RatingKey, resumable, curated, mixed bool) (*Title, error) {
	if exp == nil || series == 0 || (series.Kind() != KindShow && !series.IsPluginItemKey()) {
		return nil, nil
	}
	q := SeriesNextUpQuery()
	if series.IsPluginItemKey() {
		q.ChildScanLimit = SeriesNextUpLimit
		q.SuppressExpand = true
	}
	page, err := exp.Children(ctx, viewer, device, series, q)
	if err != nil {
		return nil, err
	}
	keys := make([]RatingKey, 0, len(page.Items))
	for _, title := range page.Items {
		keys = append(keys, title.Key)
	}
	state, err := exp.UserData(ctx, viewer, keys)
	if err != nil {
		return nil, err
	}
	if !curated {
		return SeriesNextUp(page.Items, state, series, resumable, nil), nil
	}
	episodes := regularSeriesEpisodes(page.Items, series)
	next := SelectNextEpisode(episodes, state, resumable, nil)
	if next != nil && resumable && state[next.Key].ViewOffset > 0 {
		return next, nil
	}
	var last RatingKey
	for _, ep := range episodes {
		if state[ep.Key].ContinueFinished() && (last == 0 || !state[ep.Key].LastViewedAt.Before(state[last].LastViewedAt)) {
			last = ep.Key
		}
	}
	if last == 0 {
		return next, nil
	}
	successor, handled := WatchOrderNext(ctx, exp, viewer, last, mixed)
	if !handled {
		return next, nil
	}
	if successor == nil || successor.Type != TypeMovie {
		return successor, nil
	}
	filmState, err := exp.UserData(ctx, viewer, []RatingKey{successor.Key})
	if err != nil {
		return nil, err
	}
	film := filmState[successor.Key]
	if film.ContinueFinished() && !film.LastViewedAt.Before(state[last].LastViewedAt) {
		following, _ := WatchOrderNext(ctx, exp, viewer, successor.Key, mixed)
		return following, nil
	}
	return successor, nil
}

func regularSeriesEpisodes(eps []Title, series RatingKey) []Title {
	out := make([]Title, 0, len(eps))
	for _, ep := range eps {
		if ep.Key.Kind() != KindEpisode && !(ep.Key.IsPluginItemKey() && ep.Type == core.TypeEpisode && ep.ShowKey == series) {
			continue
		}
		// Specials are skipped later by their presented season (an episode
		// order may place one inside a regular season); drop unaired ones here.
		if !ep.Released.IsZero() && ep.Released.After(time.Now()) {
			continue
		}
		if ep.Type != "" && ep.Type != core.TypeEpisode {
			continue
		}
		show := ep.ShowKey
		if show == 0 {
			show = ep.Key.Parent().Parent()
		}
		if series != 0 && show != series {
			continue
		}
		if ep.Type == "" {
			ep.Type = core.TypeEpisode
		}
		out = append(out, ep)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Season != out[j].Season {
			return out[i].Season < out[j].Season
		}
		return out[i].Episode < out[j].Episode
	})
	return out
}
