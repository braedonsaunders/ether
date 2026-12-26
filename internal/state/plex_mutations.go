package state

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// RateExact preserves the distinction between clearing a rating and writing
// another negative number. Equal values do not refresh the user's timestamps.
func (s *State) RateExact(ctx context.Context, user int64, key core.RatingKey, rating float64) error {
	value := math.Max(0, math.Min(10, rating))
	return s.rate(ctx, user, key, value, rating == -1, func(cur *row, now time.Time) (bool, bool, []Event) {
		if (rating >= 0 || rating == -1) && cur.ws.UserRating == value {
			return false, false, nil
		}
		cur.ws.UserRating = value
		cur.ws.UpdatedAt = now
		cur.ratingAt = now
		if rating == -1 {
			cur.ratingAt = time.Time{}
		}
		cur.ws.LastRatedAt = cur.ratingAt
		return false, false, []Event{{Kind: EventRated, UserID: user, Key: key, Rating: value, At: now}}
	})
}

// ScrobbleTree keeps parent counters independent of the watched-leaf totals.
// Descendant expansion is supplied by the catalogue, never a state-table scan.
func (s *State) ScrobbleTree(ctx context.Context, user int64, key core.RatingKey, leaves []core.RatingKey, watched bool) error {
	if watched && (key.Kind() == core.KindCollection || key.Kind() == core.KindSmart) {
		return nil
	}
	keys := append([]core.RatingKey{}, leaves...)
	parentOnly := map[core.RatingKey]bool{}
	seen := map[core.RatingKey]bool{}
	for _, k := range keys {
		seen[k] = true
	}
	add := func(k core.RatingKey) {
		if k != 0 && !seen[k] {
			keys = append(keys, k)
			seen[k] = true
			parentOnly[k] = true
		}
	}
	switch key.Kind() {
	case core.KindEpisode:
		if watched {
			ancestors, err := s.resolveAncestry(ctx, []core.RatingKey{key})
			if err != nil {
				return err
			}
			add(ancestors[key].ParentKey)
			add(ancestors[key].ShowKey)
		}
	case core.KindShow, core.KindSeason:
		add(key)
		if !watched && key.Kind() == core.KindShow {
			ancestors, err := s.resolveAncestry(ctx, leaves)
			if err != nil {
				return err
			}
			for _, leaf := range leaves {
				add(ancestors[leaf].ParentKey)
			}
		}
	}
	touched := parentOnly
	if !watched || key.Kind() == core.KindEpisode {
		touched = nil // an episode counts for its season and show, too
	}
	return s.writeOrQueueMarks(ctx, user, keys, touched, watched, func(ctx context.Context) error {
		if key.Kind() == core.KindShow || key.Kind() == core.KindSeason || (key.Kind() != core.KindEpisode && len(leaves) > 1) {
			return s.writePlexTree(ctx, user, keys, parentOnly, watched)
		}
		return s.writePlexMark(ctx, user, keys, parentOnly, key, watched)
	})
}

func (s *State) writePlexMark(ctx context.Context, user int64, keys []core.RatingKey, parentOnly map[core.RatingKey]bool, key core.RatingKey, watched bool) error {
	return s.update(ctx, user, keys, func(cur *row, now time.Time) (bool, bool, []Event) {
		k := cur.ws.Key
		if parentOnly[k] && watched && key.Kind() != core.KindEpisode {
			cur.ws.LastViewedAt = now
			cur.ws.UpdatedAt = now
			cur.watchAt = now
			return false, false, nil
		}
		cur.ws.UpdatedAt = now
		cur.watchAt = now
		if watched {
			applyWatchTransition(cur, completeWatch, 0, cur.ws.ViewCount+1)
			cur.ws.LastViewedAt = now
		} else {
			applyWatchTransition(cur, unwatch, 0, 0)
			cur.ws.LastViewedAt = time.Time{}
		}
		kind := EventScrobble
		if !watched {
			kind = EventUnscrobble
		}
		// Later PMS measurements distinguish manual TV scrobbles from movie history.
		history := watched && !parentOnly[k] && k.Kind() == core.KindMovie
		return history, watched, []Event{{Kind: kind, UserID: user, Key: k, Completed: watched, At: now}}
	})
}

// TouchParents applies an episode playback's timestamps and independent
// completion counters to its two ancestors without manufacturing history.
func (s *State) TouchParents(ctx context.Context, user int64, key core.RatingKey, at time.Time, completed bool) error {
	if key.Kind() != core.KindEpisode {
		return nil
	}
	ancestors, err := s.resolveAncestry(ctx, []core.RatingKey{key})
	if err != nil {
		return err
	}
	episode := ancestors[key]
	parents := make([]core.RatingKey, 0, 2)
	if episode.ParentKey.Kind() == core.KindSeason {
		parents = append(parents, episode.ParentKey)
	}
	if episode.ShowKey.Kind() == core.KindShow {
		parents = append(parents, episode.ShowKey)
	}
	if len(parents) == 0 {
		return nil
	}
	if s.pending != nil && s.pending.has(progressKey{user: user, key: parents[0]}) && s.pending.room(len(parents)) {
		// The writer is held, and the report before this one waits there.
		if err := s.queueTouches(ctx, user, parents, at, completed); !errors.Is(err, core.ErrNotAvailable) {
			return err
		}
	}
	return s.writeOrQueue(ctx, len(parents), func(ctx context.Context) error {
		return s.updateWatchAt(ctx, user, parents, at, func(cur *row, now time.Time) (bool, bool, []Event) {
			cur.ws.LastViewedAt = now
			cur.ws.UpdatedAt = now
			cur.watchAt = now
			if completed {
				cur.ws.ViewCount++
			}
			return false, false, nil
		})
	}, func() error {
		return s.queueTouches(ctx, user, parents, at, completed)
	})
}

func (s *State) queueTouches(ctx context.Context, user int64, keys []core.RatingKey, at time.Time, counts bool) error {
	for _, key := range keys {
		touch := progressWrite{at: at.UTC(), counts: counts, origin: originFrom(ctx), attribution: store.CaptureQueryAttribution(ctx)}
		if _, err := s.pending.put(progressKey{user: user, key: key}, pendingWrite{kind: watchTouch, progress: touch}); err != nil {
			return err
		}
	}
	return nil
}

// resolveAncestry preserves the encoded hierarchy for callers that construct
// State without a catalogue, and never infers parents of allocated keys.
func (s *State) resolveAncestry(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]Ancestry, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if s.ancestry != nil {
		return s.ancestry(ctx, keys)
	}
	out := make(map[core.RatingKey]Ancestry, len(keys))
	for _, key := range keys {
		if parent := key.Parent(); parent != 0 {
			switch key.Kind() {
			case core.KindEpisode:
				out[key] = Ancestry{ShowKey: parent.Parent(), ParentKey: parent}
			case core.KindSeason:
				out[key] = Ancestry{ShowKey: parent, ParentKey: parent}
			}
		}
	}
	return out, nil
}

// watchWriterPatience is how long a mark waits for the database before it is
// accepted and written later. An update of a large library builds an index that
// holds SQLite's only writer for up to half a minute.
const watchWriterPatience = time.Second

var errWatchWriterBusy = errors.New("state: the database takes no writes")

type watchWriteBeganKey struct{}

// watchWriteBegan ends the patience: a write that has begun may take its time.
func watchWriteBegan(ctx context.Context) {
	if began, ok := ctx.Value(watchWriteBeganKey{}).(func() bool); ok {
		began()
	}
}

// writeOrQueueMarks writes marks from Plex, or queues them where the writer is
// held (standalone SQLite). Queued marks are shown at once and written when the
// writer is free, at the latest when the server stops.
func (s *State) writeOrQueueMarks(ctx context.Context, user int64, keys []core.RatingKey, touched map[core.RatingKey]bool, watched bool, write func(context.Context) error) error {
	return s.writeOrQueue(ctx, len(keys), write, func() error {
		for _, key := range keys {
			var err error
			if touched[key] {
				err = s.queueTouches(ctx, user, []core.RatingKey{key}, s.now(), false)
			} else {
				err = s.queueWatchMark(ctx, user, key, watched, true)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// writeOrQueue runs write, and queue instead once write has waited for the
// writer as long as somebody waits for an answer (watchWriterPatience). queue
// holds n entries.
func (s *State) writeOrQueue(ctx context.Context, n int, write func(context.Context) error, queue func() error) error {
	s.lastSave.Store(time.Now().UnixNano())
	if s.pending == nil || !s.pending.room(n) {
		return write(ctx)
	}
	if s.pending.standsInLine() {
		return queue() // the worker waits for the writer already
	}
	wait, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(watchWriterPatience, func() { cancel(errWatchWriterBusy) })
	defer timer.Stop()
	err := write(context.WithValue(wait, watchWriteBeganKey{}, timer.Stop))
	busy := context.Cause(wait) == errWatchWriterBusy || store.IsDatabaseWriteContention(err)
	if err == nil || !busy || ctx.Err() != nil || !s.pending.room(n) {
		return err
	}
	return queue()
}
