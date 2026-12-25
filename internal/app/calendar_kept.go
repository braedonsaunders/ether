package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/calendar"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
)

// keptCalendar is what a console user sees of the kept titles on the calendar.
type keptCalendar struct {
	a    *App
	s    *keep.Service
	user keep.Principal
}

// calendarKept is that for somebody; nil if they may not see what is kept, or while
// Keep is switched off.
func (a *App) calendarKept(access admin.Access) calendar.Kept {
	p := admin.KeptPrincipal(access)
	if !p.MayView() || !a.keepOn() {
		return nil
	}
	s := a.keptService()
	if s == nil {
		return nil
	}
	return keptCalendar{a: a, s: s, user: p}
}

func (k keptCalendar) Titles(ctx context.Context, from, until time.Time) (calendar.KeptTitles, error) {
	found, err := k.s.Store.CalendarTitles(ctx, from, until)
	if err != nil {
		return calendar.KeptTitles{}, err
	}
	out := calendar.KeptTitles{Any: found.Any, Shows: found.Shows}
	out.Films, err = k.a.keptFilmDates(ctx, found.Films)
	return out, err
}

func (k keptCalendar) Words(ctx context.Context, entries []calendar.KeptEntry) (map[core.RatingKey]string, error) {
	ask := make([]keep.CalendarEntry, len(entries))
	for i, e := range entries {
		ask[i] = keep.CalendarEntry{Key: e.Key, Show: e.Show, Season: e.Season, Story: keep.StoryOf(e.Episode)}
	}
	words, err := k.s.CalendarWords(ctx, k.user, ask)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]string, len(words))
	for key, word := range words {
		out[key] = string(word)
	}
	return out, nil
}

// keptFilmDates is the one date each film stands at: when it is out at home, as Keep
// looks for it (match.HomeDay), or in cinemas while that is not known.
func (a *App) keptFilmDates(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]calendar.KeptDate, error) {
	out := make(map[core.RatingKey]calendar.KeptDate, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	home, err := a.catalog.HomeReleases(ctx, keys)
	if err != nil {
		return nil, err
	}
	video, err := a.catalog.HomeVideoReleases(ctx, keys)
	if err != nil {
		return nil, err
	}
	films, err := a.catalog.MovieSchedules(ctx, keys)
	if err != nil {
		return nil, err
	}
	for _, f := range films {
		t := f.Title
		t.HomeReleased, t.HomeVideoReleased, t.HomeReleaseChecked = home[t.Key], video[t.Key], true
		switch at := match.HomeDay(&t); {
		case at.IsZero():
			out[t.Key] = calendar.KeptDate{At: t.Released, Release: calendar.ReleaseCinema}
		case t.HomeVideoReleased.IsZero(): // on television is all that is known
			out[t.Key] = calendar.KeptDate{At: at}
		default:
			out[t.Key] = calendar.KeptDate{At: at, Release: calendar.ReleaseDigital}
		}
	}
	return out, nil
}
