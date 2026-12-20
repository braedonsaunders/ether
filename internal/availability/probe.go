package availability

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// titleCheck retains the last outcome from databases with older title checks.
type titleCheck struct {
	checked       time.Time
	state, reason string
}

func (s *Service) readTitleCheck(ctx context.Context, key core.RatingKey, gatePolicy string) (titleCheck, error) {
	var checked int64
	var c titleCheck
	err := s.db.QueryRowContext(ctx, `SELECT checked_at,state,reason FROM availability_title_checks WHERE rating_key=? AND gate_policy=?`, int64(key), gatePolicy).Scan(&checked, &c.state, &c.reason)
	if errors.Is(err, sql.ErrNoRows) {
		return titleCheck{}, nil
	}
	if err != nil {
		return titleCheck{}, err
	}
	if checked > 0 {
		c.checked = time.Unix(checked, 0)
	}
	return c, nil
}

func catalogHomeReleaseAdmission(earliest time.Time, offsetDays int) time.Time {
	if earliest.IsZero() || offsetDays == 0 {
		return earliest
	}
	return earliest.Add(time.Duration(offsetDays) * 24 * time.Hour)
}

func (s *Service) acceptDigitalReleases(ctx context.Context, keys []core.RatingKey, now time.Time, offsetDays int, acceptable map[core.RatingKey]bool) {
	h, ok := s.d.Catalog.(interface {
		HomeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	})
	if !ok {
		return
	}
	got, err := h.HomeReleases(ctx, keys)
	if err != nil {
		return
	}
	for k, at := range got {
		if !at.IsZero() && !catalogHomeReleaseAdmission(at, offsetDays).After(now) {
			acceptable[k] = true
		}
	}
}

func (s *Service) acceptDigitalMovies(ctx context.Context, keys []core.RatingKey, titles map[core.RatingKey]*core.Title, input discoverySnapshot, acceptable map[core.RatingKey]bool) {
	if len(keys) == 0 {
		return
	}
	if !input.catalogDigital {
		if input.availability.DigitalDateEvidence {
			s.acceptDigitalReleases(ctx, keys, input.now, input.availability.HomeReleaseOffsetDays, acceptable)
		}
		return
	}

	// Catalogue discovery also accepts a found home release or an older movie
	// with no known home date. Look up dates in bulk because some summaries
	// omit them. An existing scheduled date takes precedence over cinema age.
	s.acceptObservedHomeReleases(ctx, keys, acceptable)
	h, ok := s.d.Catalog.(interface {
		HomeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	})
	if !ok {
		return
	}
	dates, err := h.HomeReleases(ctx, keys)
	if err != nil {
		return
	}
	for _, key := range keys {
		title := titles[key]
		date, stored := dates[key]
		if !stored {
			date = title.HomeReleased
		}
		if date.IsZero() {
			if catalog.HomeReleaseAgeAdmitted(title, input.now) {
				acceptable[key] = true
			}
		} else if input.availability.DigitalDateEvidence && !catalogHomeReleaseAdmission(date, input.availability.HomeReleaseOffsetDays).After(input.now) {
			acceptable[key] = true
		}
	}
}

// WatchlistEvidence reads evidence accumulated by the release feeds and actual
// playback. Saving or syncing an item does not schedule a title search.
func (s *Service) WatchlistEvidence(ctx context.Context, title *core.Title) (ready, handled bool, err error) {
	input := s.discoverySnapshot()
	kind := hiddenMovies
	if title.Type == core.TypeEpisode {
		kind = hiddenShows
	}
	if !input.availability.Monitor || input.availability.ModeFor(kind) != config.ModePlayable || !s.hasGateTable {
		return false, false, nil
	}
	if s.visibleGateKeys(ctx, input.gatePolicy, []core.RatingKey{title.Key})[title.Key] {
		return true, true, nil
	}
	// Older releases are outside this gate. Let the watchlist try its
	// existing cached release path for them.
	return false, input.needsEvidence(*title), nil
}
