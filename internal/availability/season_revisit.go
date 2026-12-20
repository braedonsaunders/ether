package availability

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// seasonRevisitInterval spaces the background passes over seasons a
	// viewer opened or played.
	seasonRevisitInterval = 15 * time.Minute
	// seasonRevisitWindow is how long after an episode's air date the
	// background pass keeps looking for it. Each season still waits
	// seasonRevealCooldown between searches and shares seasonRevealHourlyMax.
	seasonRevisitWindow = 4 * 24 * time.Hour
	// seasonRevisitHorizon bounds which reveal rows are read: a season last
	// looked at earlier than this is no longer being followed.
	seasonRevisitHorizon = 30 * 24 * time.Hour
	seasonRevisitRows    = 256
	// seasonRevisitStarts bounds the searches one pass starts.
	seasonRevisitStarts = 4
)

// airedHidden reports an episode that has aired but that the playable gate
// still hides because no release has been verified for it.
func airedHidden(ep core.Title, now time.Time, input discoverySnapshot) bool {
	return ep.Season > 0 && ep.Episode > 0 && ep.IsReleased(now) && input.needsEvidence(ep)
}

// revisitSeasons repeats the season search for seasons a viewer opened or
// played when one of their episodes aired after that search and is still
// hidden. Without it such an episode is found only if a release feed lists
// it, and a feed that exhausts its daily page allowance skips releases.
func (s *Service) revisitSeasons(ctx context.Context, cfg config.Availability) {
	if s == nil || s.d.Search == nil || !s.hasSeasonRevealTable || cfg.ModeFor(hiddenShows) != config.ModePlayable {
		return
	}
	now := s.now()
	s.revealMu.Lock()
	if !s.revisitAt.IsZero() && now.Sub(s.revisitAt) < seasonRevisitInterval {
		s.revealMu.Unlock()
		return
	}
	s.revisitAt = now
	s.revealMu.Unlock()

	rows, err := s.db.QueryContext(ctx, `SELECT season_key FROM availability_season_reveal
 WHERE checked_at>? AND checked_at<=? ORDER BY checked_at DESC LIMIT ?`,
		now.Add(-seasonRevisitHorizon).Unix(), now.Add(-seasonRevealCooldown).Unix(), seasonRevisitRows)
	if err != nil {
		return
	}
	var seasons []core.RatingKey
	for rows.Next() {
		var key int64
		if rows.Scan(&key) == nil {
			seasons = append(seasons, core.RatingKey(key))
		}
	}
	rows.Close()

	input := s.discoverySnapshot()
	started := 0
	for _, key := range seasons {
		if started >= seasonRevisitStarts || ctx.Err() != nil {
			return
		}
		episodes, err := s.seasonEpisodes(ctx, key)
		if err != nil || len(episodes) == 0 {
			continue
		}
		var waiting []core.RatingKey
		for _, ep := range episodes {
			aired := cmp.Or(ep.EpisodeAirDate, ep.Released)
			// The query already skipped seasons searched within the cooldown,
			// so a hidden episode is retried on that cadence until the window ends.
			if !aired.IsZero() && now.Sub(aired) <= seasonRevisitWindow && airedHidden(ep, now, input) {
				waiting = append(waiting, ep.Key)
			}
		}
		if len(waiting) == 0 {
			continue
		}
		if found := s.gateKeys(ctx, "closed=0 AND ", nil, waiting); len(found) == len(waiting) {
			continue
		}
		s.startSeasonReveal(core.WithCachedIndexerSearch(core.WithUnattendedSearch(s.bgCtx)), key, true)
		started++
	}
}
