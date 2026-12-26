package state

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Own kinds of pending writes (progressKey.own).
const (
	watchRating           watchActionKind = "rating"
	watchRestore          watchActionKind = "restore"           // from state_continue_hidden
	watchRestoreDismissed watchActionKind = "restore-dismissed" // from Discovery's list
)

// writeOwn writes w.run, or keeps it for later while the writer is held. A newer
// one of the same key replaces one that waits, so it goes behind it.
func (s *State) writeOwn(ctx context.Context, k progressKey, w pendingWrite) error {
	w.kind = k.own
	w.progress = progressWrite{at: s.now().UTC(), origin: originFrom(ctx), attribution: store.CaptureQueryAttribution(ctx)}
	queue := func() error {
		_, err := s.pending.put(k, w)
		return err
	}
	if s.pending != nil && s.pending.has(k) && s.pending.room(1) {
		return queue()
	}
	return s.writeOrQueue(ctx, 1, w.run, queue)
}

func (p *pendingWrites) has(k progressKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.entries[k]
	return ok
}

// rate writes a rating with the time it was given.
func (s *State) rate(ctx context.Context, user int64, key core.RatingKey, value float64, cleared bool, change rowChange) error {
	at := s.now().UTC()
	return s.writeOwn(ctx, progressKey{user, key, watchRating}, pendingWrite{rating: value, cleared: cleared, run: func(ctx context.Context) error {
		return s.updateAt(ctx, user, []core.RatingKey{key}, at, func(cur *row, now time.Time) (bool, bool, []Event) {
			if cur.ratingAt.After(now) {
				cur.skipSave = true
				return false, false, nil
			}
			return change(cur, now)
		})
	}})
}

func (s *State) pendingRatings(user int64, keys []core.RatingKey) map[core.RatingKey]pendingWrite {
	if s == nil || s.pending == nil {
		return nil
	}
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	var out map[core.RatingKey]pendingWrite
	for _, key := range keys {
		if w, ok := s.pending.entries[progressKey{user, key, watchRating}]; ok {
			if out == nil {
				out = make(map[core.RatingKey]pendingWrite)
			}
			out[key] = w
		}
	}
	return out
}

func overlayRatings(out map[core.RatingKey]core.WatchStatus, rated map[core.RatingKey]pendingWrite) {
	for key, w := range rated {
		status := out[key]
		if status.LastRatedAt.After(w.progress.at) {
			continue
		}
		status.Key, status.UserRating, status.LastRatedAt = key, w.rating, w.progress.at
		if w.cleared {
			status.LastRatedAt = time.Time{}
		}
		out[key] = status
	}
}

// restores reports whether a title that is still stored as removed from Continue
// Watching waits to be taken back.
func (s *State) restores(user int64, key core.RatingKey, list watchActionKind) bool {
	return s != nil && s.pending != nil && s.pending.has(progressKey{user, key, list})
}

// RestoreDismissed runs the write that takes a title off Discovery's list of
// dismissed ones. While the writer is held it waits here, and DismissedRestored
// tells of it.
func (s *State) RestoreDismissed(ctx context.Context, user int64, key core.RatingKey, run func(context.Context) error) error {
	return s.writeOwn(ctx, progressKey{user, key, watchRestoreDismissed}, pendingWrite{run: run})
}

func (s *State) DismissedRestored(user int64, key core.RatingKey) bool {
	return s.restores(user, key, watchRestoreDismissed)
}
