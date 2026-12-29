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
	watchRating watchActionKind = "rating"
	// The two lists of titles that somebody has taken off Continue Watching. An entry puts
	// one back, or takes it off (hide): the one given last counts.
	watchRestore          watchActionKind = "restore"           // state_continue_hidden
	watchRestoreDismissed watchActionKind = "restore-dismissed" // Discovery's list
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
		// One that waits is older, and must not come back from the notebook.
		if s.pending != nil && s.pending.has(k) {
			if err := s.storeOwnNow(ctx, []progressKey{k}); err != nil {
				return err
			}
		}
		if err := s.lockWrites(ctx); err != nil {
			return err
		}
		events, err := s.applyOwnLocked(ctx, k, w, false)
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

// storeOwnNow stores entries of own kinds without waiting for their turn, and has the
// database say so in the same transaction: their lines in the notebook count no more.
func (s *State) storeOwnNow(ctx context.Context, keys []progressKey) error {
	if len(keys) == 0 {
		return nil
	}
	events, err := s.storeOwn(ctx, keys)
	s.publishWatchEvents(ctx, events, false)
	return err
}

func (s *State) storeOwn(ctx context.Context, keys []progressKey) ([]Event, error) {
	if err := s.lockWrites(ctx); err != nil {
		return nil, err
	}
	defer s.unlockWrites()
	// Read under the lock: the worker may have stored some meanwhile.
	var waiting []progressKey
	var writes []pendingWrite
	s.pending.mu.Lock()
	for _, k := range keys {
		if w, ok := s.pending.entries[k]; ok {
			waiting, writes = append(waiting, k), append(writes, w)
		}
	}
	s.pending.mu.Unlock()
	if len(waiting) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	watchWriteBegan(ctx)
	grouped := context.WithValue(ctx, watchGroupKey{}, &watchGroup{tx})
	var events []Event
	for i, k := range waiting {
		applied, err := s.applyOwnLocked(grouped, k, writes[i], true)
		if err != nil {
			return nil, err
		}
		events = append(events, applied...)
	}
	settled, err := s.pending.settle(ctx, tx, waiting, writes)
	if err != nil {
		return nil, err
	}
	err = tx.Commit()
	settled(err == nil)
	if err != nil {
		return nil, err
	}
	for i, k := range waiting {
		s.pending.acknowledge(k, writes[i])
	}
	s.gen.Add(1)
	return events, nil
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
		if w.hide {
			_, err = s.hideTx(ctx, tx, k.user, w.item, k.key, w.progress.at, w.progress.at, false)
		} else {
			err = restoreContinue(ctx, tx, k.user, k.key)
		}
	case watchRestoreDismissed:
		if change := s.changeDismissed.Load(); change != nil {
			var at time.Time
			if w.hide {
				at = w.progress.at
			}
			err = (*change)(ctx, tx, k.user, k.key, at)
		} else {
			err = errors.New("state: Discovery's list is not there yet")
		}
	default:
		if _, _, ok := k.list(); ok {
			err = s.storeListChange(ctx, tx, k, w)
		} else {
			err = fmt.Errorf("state: unknown kind of a pending write %q", k.own)
		}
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

// waitingRemoval returns what waits for a title on one of the lists of those taken off
// Continue Watching: since when it is off, zero if it is put back.
func (s *State) waitingRemoval(user int64, key core.RatingKey, list watchActionKind) (off time.Time, waits bool) {
	if s == nil || s.pending == nil {
		return time.Time{}, false
	}
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	w, waits := s.pending.entries[progressKey{user, key, list}]
	if w.hide {
		off = w.progress.at
	}
	return off, waits
}

// RestoreDismissed takes a title off Discovery's list of dismissed ones, and Dismiss puts it
// there (SetDismissedChange). While the writer is held that waits here, and
// DismissalWaiting tells of it.
func (s *State) RestoreDismissed(ctx context.Context, user int64, key core.RatingKey) error {
	return s.writeOwn(ctx, progressKey{user, key, watchRestoreDismissed}, pendingWrite{})
}

func (s *State) Dismiss(ctx context.Context, user int64, key core.RatingKey) error {
	return s.writeOwn(ctx, progressKey{user, key, watchRestoreDismissed}, pendingWrite{hide: true})
}

// SetDismissedChange sets what those two write. Discovery owns the list; a zero time takes
// the title off it.
func (s *State) SetDismissedChange(change func(ctx context.Context, tx *sql.Tx, user int64, key core.RatingKey, dismissed time.Time) error) {
	s.changeDismissed.Store(&change)
	if s.pending != nil {
		s.pending.signal() // some may have waited for it
	}
}

// DismissalWaiting reports whether something waits for a title on Discovery's list, and
// whether that is a dismissal.
func (s *State) DismissalWaiting(user int64, key core.RatingKey) (dismissed, waits bool) {
	off, waits := s.waitingRemoval(user, key, watchRestoreDismissed)
	return !off.IsZero(), waits
}
