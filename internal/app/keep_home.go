package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
)

// keptTitle is the title a Keep job works for: as the catalogue shows it, or a
// film it hides only because that is not out, or not out at home, yet. The job
// waits for such a film; it is not gone.
func (a *App) keptTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	t, err := a.catalog.Get(ctx, key)
	if !errors.Is(err, core.ErrNotFound) || key.Kind() != core.KindMovie {
		return t, err
	}
	stored, serr := a.catalog.CachedTitle(ctx, key)
	if serr != nil || stored == nil || stored.Adult {
		return t, err
	}
	if stored.IsFutureRelease(time.Now()) || a.catalog.MovieReleaseHold(ctx, *stored).Code == "release_gate_home" {
		return stored, nil
	}
	return t, err
}

// homeRules is what decides, besides its dates, when Keep searches for a film.
func (a *App) homeRules(ctx context.Context, t *core.Title) (match.HomeRules, error) {
	out := a.homeSettings()
	pin, pinned := a.resolver.PinFor(t.Key)
	out.Pinned = pinned && !pin.Fallback
	var err error
	if s := a.availabilityLive.Load(); s != nil {
		out.Seen, err = s.HomeReleaseSeen(ctx, t.Key)
	}
	return out, err
}

func (a *App) homeSettings() match.HomeRules {
	c := a.cfg.Read().Availability
	return match.HomeRules{Mode: c.ModeFor("movie"), OffsetDays: c.HomeReleaseOffsetDays}
}

// homeWaits are the films in cinemas that wait for their home release.
func (a *App) homeWaits(ctx context.Context, films []core.Title) (map[core.RatingKey]keep.HomeWait, error) {
	keys := make([]core.RatingKey, len(films))
	for i, t := range films {
		keys[i] = t.Key
	}
	home, err := a.catalog.HomeReleases(ctx, keys)
	if err != nil {
		return nil, err
	}
	out, now, rules := map[core.RatingKey]keep.HomeWait{}, time.Now(), a.homeSettings()
	for _, t := range films {
		t.HomeReleased, t.HomeReleaseChecked = home[t.Key], true
		if f := match.SearchFrom(&t, rules, now); f.Out && !f.Search {
			out[t.Key] = keep.HomeWait{Date: f.Date, From: f.From}
		}
	}
	return out, nil
}
