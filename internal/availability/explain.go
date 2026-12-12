package availability

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// TitleEvidence is why a movie is shown or hidden. Codes are for the owner
// console; they are not sentences.
type TitleEvidence struct {
	Code      string `json:"code"`
	CheckedAt int64  `json:"checkedAt,omitempty"`
	NextCheck int64  `json:"nextCheck,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func (s *Service) Explain(ctx context.Context, key core.RatingKey) (TitleEvidence, error) {
	t, err := s.d.Catalog.CachedTitle(ctx, key)
	if err != nil || t == nil {
		return TitleEvidence{Code: "unknown"}, err
	}
	input := s.snapshotFor(ctx)
	if !input.needsEvidence(*t) {
		return TitleEvidence{Code: "outside"}, nil
	}
	visible := len(s.FilterDiscovery(ctx, []core.Title{*t})) == 1
	var checked, next int64
	var state, reason string
	qerr := s.db.QueryRowContext(ctx, `SELECT checked_at,next_check,state,reason FROM availability_title_checks WHERE rating_key=?`, int64(key)).Scan(&checked, &next, &state, &reason)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return TitleEvidence{}, qerr
	}
	out := TitleEvidence{CheckedAt: checked, NextCheck: next, Reason: reason}
	if visible {
		if state == "found" || s.isGateOpen(ctx, s.currentGatePolicy(), key) || s.hasPlayableObservation(ctx, key) {
			out.Code = "playable"
			return out, nil
		}
		out.Code = "digital"
		return out, nil
	}
	if state == "quality" {
		out.Code = "quality"
		return out, nil
	}
	if input.availability.ModeFor(hiddenMovies) == config.ModeDigital && s.theatricalOnlyMovies(ctx, []core.RatingKey{key})[key] {
		out.Code = "theatrical"
		return out, nil
	}
	out.Code = "searching"
	return out, nil
}

func (s *Service) hasPlayableObservation(ctx context.Context, key core.RatingKey) bool {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_releases WHERE rating_key=? AND state='verified')`, int64(key)).Scan(&ok)
	return err == nil && ok
}

func (s *Service) theatricalOnlyMovies(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]bool {
	h, ok := s.d.Catalog.(interface {
		TheatricalOnlyMovies(context.Context, []core.RatingKey) map[core.RatingKey]bool
	})
	if !ok {
		return nil
	}
	return h.TheatricalOnlyMovies(ctx, keys)
}

// AwaitingDigitalRelease reports that Ether has no recorded playable source
// for a movie with a future home date or in date-based discovery's proof window.
func (s *Service) AwaitingDigitalRelease(ctx context.Context, t core.Title) bool {
	if s == nil || t.Type != core.TypeMovie || t.Key.IsPluginKey() || t.Released.IsZero() {
		return false
	}
	_, cfg := s.discoverySnap()
	now := s.now()
	futureHomeDate := t.HomeReleaseChecked && t.HomeReleased.After(now)
	recentDigital := cfg.ModeFor(hiddenMovies) == config.ModeDigital && evidenceWindow(t, now, cfg) &&
		now.Sub(t.Released) < time.Duration(cfg.EffectiveMovieEvidenceDays())*24*time.Hour
	if !futureHomeDate && !recentDigital {
		return false
	}
	if s.hasGateTable && s.visibleGateKeys(ctx, s.currentGatePolicy(), []core.RatingKey{t.Key})[t.Key] {
		return false
	}
	var verified bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM availability_releases WHERE rating_key=? AND state='verified')`, t.Key).Scan(&verified)
	return err == nil && !verified
}
