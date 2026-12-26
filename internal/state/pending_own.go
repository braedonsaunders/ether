package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// writeOwn writes w, or keeps it for later while the writer is held. A newer one of
// the same key replaces one that waits, so it goes behind it.
func (s *State) writeOwn(ctx context.Context, k progressKey, w pendingWrite) error {
	w.kind = k.own
	if w.progress.at.IsZero() {
		w.progress.at = s.now().UTC()
	}
	w.progress.origin, w.progress.attribution = originFrom(ctx), store.CaptureQueryAttribution(ctx)
	direct := func(ctx context.Context) error {
		if err := s.lockWrites(ctx); err != nil {
			return err
		}
		events, err := s.applyOwnLocked(ctx, k, w, false)
		if err == nil && s.pending != nil {
			if waits, seq, ok := s.pending.waitsSince(k); ok && !waits.After(w.progress.at) {
				s.pending.remove(k, seq)
			}
		}
		s.unlockWrites()
		if err == nil {
			s.publishWatchEvents(ctx, events, true)
		}
		return err
	}
	if s.pending == nil {
		return direct(ctx)
	}
	// Two at once: the second waits for the first to be written or to wait here, so
	// that the one given last is written last.
	done, err := s.pending.takeTurn(ctx, k)
	if err != nil {
		return err
	}
	defer done()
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
	if s.pending.has(k) && s.pending.room(1) {
		return queue()
	}
	return s.writeOrQueue(ctx, 1, direct, queue)
}

// takeTurn waits until nobody else writes k and returns what ends the turn.
func (p *pendingWrites) takeTurn(ctx context.Context, k progressKey) (func(), error) {
	for {
		p.mu.Lock()
		busy := p.turns[k]
		if busy == nil {
			if p.turns == nil {
				p.turns = make(map[progressKey]chan struct{})
			}
			mine := make(chan struct{})
			p.turns[k] = mine
			p.mu.Unlock()
			return func() {
				p.mu.Lock()
				delete(p.turns, k)
				p.mu.Unlock()
				close(mine)
			}, nil
		}
		p.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// applyOwnLocked writes an entry of an own kind. late says that it waited.
func (s *State) applyOwnLocked(ctx context.Context, k progressKey, w pendingWrite, late bool) ([]Event, error) {
	ctx = WithOrigin(ctx, w.progress.origin)
	if late {
		ctx = w.progress.attribution.WithContext(ctx)
	}
	if k.own == watchRating {
		return s.writeRowsLocked(ctx, k.user, []core.RatingKey{k.key}, w.progress.at, s.ratingChange(k, w, late))
	}
	tx, commit, rollback, err := s.beginWatchTx(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback()
	switch k.own {
	case watchRestore:
		err = restoreContinue(ctx, tx, k.user, k.key)
	case watchRestoreDismissed:
		if restore := s.restoreDismissed.Load(); restore != nil {
			err = (*restore)(ctx, tx, k.user, k.key)
		} else {
			err = errors.New("state: Discovery's list is not there yet")
		}
	default:
		err = fmt.Errorf("state: unknown kind of a pending write %q", k.own)
	}
	if err != nil {
		return nil, err
	}
	return nil, commit()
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

// waits reports whether the entry of k with this number still waits.
func (p *pendingWrites) waits(k progressKey, seq uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.entries[k]
	return ok && w.seq == seq
}

// ratingChange writes a rating with the time it was given.
func (s *State) ratingChange(k progressKey, w pendingWrite, late bool) rowChange {
	return func(cur *row, at time.Time) (bool, bool, []Event) {
		if late && ratedSince(cur.ratingAt, at, s.now()) {
			cur.skipSave = true
			return false, false, nil
		}
		if w.exact && cur.ws.UserRating == w.rating {
			return false, false, nil
		}
		cur.ws.UserRating = w.rating
		cur.ws.UpdatedAt = at
		cur.ratingAt = at
		if w.cleared {
			cur.ratingAt = time.Time{}
		}
		return false, false, []Event{{Kind: EventRated, UserID: k.user, Key: cur.ws.Key, Rating: w.rating, At: at}}
	}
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

// RestoreDismissed takes a title off Discovery's list of dismissed ones
// (SetDismissedRestorer). While the writer is held that waits here, and
// DismissedRestored tells of it.
func (s *State) RestoreDismissed(ctx context.Context, user int64, key core.RatingKey) error {
	return s.writeOwn(ctx, progressKey{user, key, watchRestoreDismissed}, pendingWrite{})
}

// SetDismissedRestorer sets what RestoreDismissed writes. Discovery owns the list.
func (s *State) SetDismissedRestorer(restore func(ctx context.Context, tx *sql.Tx, user int64, key core.RatingKey) error) {
	s.restoreDismissed.Store(&restore)
	if s.pending != nil {
		s.pending.signal() // some may have waited for it
	}
}

func (s *State) DismissedRestored(user int64, key core.RatingKey) bool {
	return s.restores(user, key, watchRestoreDismissed)
}
