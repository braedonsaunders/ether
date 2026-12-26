package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// begunTTL is how long the begun episodes of a viewer answer for the next page.
	begunTTL = 10 * time.Second
	// begunAge is how long ago somebody can have watched an episode that waits.
	begunAge = 90 * 24 * time.Hour
)

type begunEpisodes struct {
	keys  []core.RatingKey
	until time.Time
}

// begunWaiting are the waiting episodes that this viewer has begun or watched. They
// stay where they were for them, and are shown to nobody else for it.
func (s *Service) begunWaiting(ctx context.Context, input discoverySnapshot) []core.RatingKey {
	viewer := core.CatalogViewerID(ctx)
	if viewer == 0 || !s.hasWatchState || !s.hasCatalogTitles || !s.hasGateTable || input.gatePolicy == "" ||
		input.availability.ModeFor(hiddenShows) != config.ModePlayable {
		return nil
	}
	s.begunMu.Lock()
	known, ok := s.begun[viewer]
	s.begunMu.Unlock()
	if ok && input.now.Before(known.until) {
		return known.keys
	}
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT w.rating_key FROM state_watch w JOIN catalog_titles e ON e.key=w.rating_key
 WHERE w.user_id=? AND w.last_viewed_at>? AND (w.view_offset_ns>0 OR w.view_count>0)
 AND e.type='episode' AND e.released_ts>? AND e.released_ts<=? AND NOT `+store.AvailabilityGateVisibleSQL("e.key")+` ORDER BY w.last_viewed_at DESC LIMIT 200`,
		viewer, input.now.Add(-begunAge).UnixNano(), input.episodeGateCutoff.Unix(), input.now.Unix(), input.gatePolicy)
	if err != nil {
		return known.keys
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if rows.Scan(&key) != nil {
			return known.keys
		}
		keys = append(keys, key)
	}
	if rows.Err() != nil {
		return known.keys
	}
	s.begunMu.Lock()
	defer s.begunMu.Unlock()
	if len(s.begun) >= 256 {
		clear(s.begun)
	}
	if s.begun == nil {
		s.begun = map[int64]begunEpisodes{}
	}
	s.begun[viewer] = begunEpisodes{keys, input.now.Add(begunTTL)}
	return keys
}

// withBegun puts the viewer's begun episodes back into a list, each in its place.
func (s *Service) withBegun(ctx context.Context, items, kept []core.Title, input discoverySnapshot) []core.Title {
	if len(kept) == len(items) {
		return kept
	}
	begun := keySet(s.begunWaiting(ctx, input))
	if len(begun) == 0 {
		return kept
	}
	for _, t := range kept {
		begun[t.Key] = true
	}
	out := make([]core.Title, 0, len(items))
	for _, t := range items {
		if begun[t.Key] {
			out = append(out, t)
		}
	}
	return out
}
