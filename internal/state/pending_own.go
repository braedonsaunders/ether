package state

import (
	"context"
	"errors"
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

// writeOwn runs direct, or keeps w for later while the writer is held. A newer one
// of the same key replaces one that waits, so it goes behind it.
func (s *State) writeOwn(ctx context.Context, k progressKey, w pendingWrite, direct func(context.Context) error) error {
	w.kind = k.own
	if w.progress.at.IsZero() {
		w.progress.at = s.now().UTC()
	}
	w.progress.origin, w.progress.attribution = originFrom(ctx), store.CaptureQueryAttribution(ctx)
	queue := func() error {
		_, err := s.pending.put(k, w)
		if !errors.Is(err, core.ErrNotAvailable) {
			return err
		}
		// Something that needs all of the viewer's writes stored has closed the
		// queue. Nothing older of this key may follow a newer write.
		for s.pending.has(k) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
		return direct(ctx)
	}
	if s.pending != nil && s.pending.has(k) && s.pending.room(1) {
		return queue()
	}
	return s.writeOrQueue(ctx, 1, direct, queue)
}

func (p *pendingWrites) has(k progressKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.entries[k]
	return ok
}

// waitsSince returns when the entry of k that waits was given.
func (p *pendingWrites) waitsSince(k progressKey) (at time.Time, seq uint64, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.entries[k]
	return w.progress.at, w.seq, ok
}

// rate writes a rating with the time it was given.
func (s *State) rate(ctx context.Context, user int64, key core.RatingKey, value float64, cleared bool, change rowChange) error {
	at := s.now().UTC()
	k := progressKey{user, key, watchRating}
	write := func(ctx context.Context, late bool) error {
		if err := s.lockWrites(ctx); err != nil {
			return err
		}
		if late {
			if waits, _, ok := s.pending.waitsSince(k); !ok || !waits.Equal(at) {
				s.unlockWrites()
				return nil // a newer one has been written, or waits
			}
		}
		events, err := s.writeRowsLocked(ctx, user, []core.RatingKey{key}, at, func(cur *row, _ time.Time) (bool, bool, []Event) {
			if late && ratedSince(cur.ratingAt, at, s.now()) {
				cur.skipSave = true
				return false, false, nil
			}
			return change(cur, at)
		})
		if err == nil && !late && s.pending != nil {
			if waits, seq, ok := s.pending.waitsSince(k); ok && !waits.After(at) {
				s.pending.remove(k, seq)
			}
		}
		s.unlockWrites()
		if err == nil {
			s.publishWatchEvents(ctx, events, true)
		}
		return err
	}
	return s.writeOwn(ctx, k, pendingWrite{rating: value, cleared: cleared, progress: progressWrite{at: at}, run: func(ctx context.Context) error {
		return write(ctx, true)
	}}, func(ctx context.Context) error {
		return write(ctx, false)
	})
}

// ratedSince reports whether a rating stored as given at stored is newer than one
// of at. Another server's clock can be ahead: a time that has not come yet says
// nothing.
func ratedSince(stored, at, now time.Time) bool {
	return stored.After(at) && !stored.After(now)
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

func overlayRatings(out map[core.RatingKey]core.WatchStatus, rated map[core.RatingKey]pendingWrite, now time.Time) {
	for key, w := range rated {
		status := out[key]
		if ratedSince(status.LastRatedAt, w.progress.at, now) {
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
	return s.writeOwn(ctx, progressKey{user, key, watchRestoreDismissed}, pendingWrite{run: run}, run)
}

func (s *State) DismissedRestored(user int64, key core.RatingKey) bool {
	return s.restores(user, key, watchRestoreDismissed)
}
