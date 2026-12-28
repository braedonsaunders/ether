package availability

import (
	"context"
	"slices"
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
	keys   []core.RatingKey
	others []core.RatingKey // begun a moment ago, and they don't wait
	until  time.Time
}

// begunWaiting are the waiting episodes that this viewer has begun or watched. They
// stay where they were for them, and are shown to nobody else for it. A mark as watched
// isn't a play: whoever marks a season marks what waits in it, too, and there is nothing
// to play. A position counts before it is stored: the other lists of the viewer know it
// by then, too.
func (s *Service) begunWaiting(ctx context.Context, input discoverySnapshot) []core.RatingKey {
	viewer := core.CatalogViewerID(ctx)
	if viewer == 0 || !s.hasWatchState || !s.hasCatalogTitles || !s.hasGateTable || input.gatePolicy == "" ||
		input.availability.ModeFor(hiddenShows) != config.ModePlayable {
		return nil
	}
	s.begunMu.Lock()
	known, ok := s.begun[viewer]
	s.begunMu.Unlock()
	fresh := ok && input.now.Before(known.until)
	if !fresh {
		keys, err := s.waitingOf(ctx, input, `state_watch w JOIN catalog_titles e ON e.key=w.rating_key WHERE w.user_id=? AND w.last_viewed_at>? AND `+store.WasPlayedSQL("w"), `w.last_viewed_at DESC`,
			viewer, input.now.Add(-begunAge).UnixNano())
		if err != nil {
			return known.keys
		}
		known = begunEpisodes{keys: keys, until: input.now.Add(begunTTL)}
	}
	var pending []core.RatingKey
	if s.d.PendingPlays != nil {
		pending = slices.DeleteFunc(s.d.PendingPlays(viewer), func(key core.RatingKey) bool {
			return key.Kind() != core.KindEpisode || slices.Contains(known.keys, key) || slices.Contains(known.others, key)
		})
	}
	if fresh && len(pending) == 0 {
		return known.keys
	}
	if len(pending) > 0 {
		source, encoded := s.discoveryKeys(pending)
		waiting, err := s.waitingOf(ctx, input, `catalog_titles e WHERE e.key IN (`+source+`)`, `e.key`, encoded)
		if err != nil {
			return known.keys
		}
		// The remembered lists are in use elsewhere and never changed.
		known.keys = slices.Concat(known.keys, waiting)
		known.others = slices.Concat(known.others, slices.DeleteFunc(pending, func(key core.RatingKey) bool { return slices.Contains(waiting, key) }))
	}
	s.begunMu.Lock()
	defer s.begunMu.Unlock()
	if len(s.begun) >= 256 {
		clear(s.begun)
	}
	if s.begun == nil {
		s.begun = map[int64]begunEpisodes{}
	}
	s.begun[viewer] = known
	return known.keys
}

// waitingOf are the episodes of a list that wait for a copy.
func (s *Service) waitingOf(ctx context.Context, input discoverySnapshot, from, order string, args ...any) ([]core.RatingKey, error) {
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT e.key FROM `+from+`
 AND e.type='episode' AND e.released_ts>? AND e.released_ts<=? AND NOT `+store.AvailabilityGateVisibleSQL("e.key")+` ORDER BY `+order+` LIMIT 200`,
		append(args, input.episodeGateCutoff.Unix(), input.now.Unix(), input.gatePolicy)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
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
