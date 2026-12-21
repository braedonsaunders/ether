package state

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// Two rating keys can be one title: the catalogue links a title's old key to
// its current one. The queue holds writes under the key they came with, and a
// link can appear while they wait, so which of them share a title is only
// certain inside a write transaction. Each transaction checks there that no
// older accepted write to its titles is still queued, and gives way to one.

// watchOrderAttempts bounds how often a write gives way.
const watchOrderAttempts = 8

// watchOrderError names queued writes that must be applied first.
type watchOrderError struct{ keys []core.RatingKey }

func (*watchOrderError) Error() string {
	return "state: older accepted watch changes to this title are not applied yet"
}

// watchTurnKey carries the queued action a transaction applies. A direct
// write has none and follows everything queued.
type watchTurnKey struct{}

type watchTurn struct {
	key core.RatingKey
	seq uint64
}

// checkWatchOrder runs in the transaction that writes titles, which are
// already resolved. requested are the keys a direct write folded itself.
func (s *State) checkWatchOrder(ctx context.Context, tx *sql.Tx, user int64, requested, titles []core.RatingKey) error {
	if s.pending == nil || !s.pending.durable() {
		return nil
	}
	turn, queued := ctx.Value(watchTurnKey{}).(watchTurn)
	if queued {
		requested = []core.RatingKey{turn.key}
	} else {
		turn.seq = math.MaxUint64
	}
	older := s.pending.queuedBefore(user, turn.seq, !queued)
	older = slices.DeleteFunc(older, func(key core.RatingKey) bool { return slices.Contains(requested, key) })
	if len(older) == 0 {
		return nil
	}
	links, err := s.titleLinks(ctx, tx, older)
	if err != nil {
		return err
	}
	var first []core.RatingKey
	for _, key := range older {
		title := key
		if linked := links[key]; linked != 0 {
			title = linked
		}
		if slices.Contains(titles, title) {
			first = append(first, key)
		}
	}
	if len(first) != 0 {
		return &watchOrderError{keys: first}
	}
	return nil
}

func (s *State) titleLinks(ctx context.Context, tx *sql.Tx, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
	if s.resolveTitleAliases != nil {
		return s.resolveTitleAliases(ctx, tx, keys)
	}
	links := make(map[core.RatingKey]core.RatingKey)
	if s.resolveTitleAlias == nil {
		return links, nil
	}
	for _, key := range keys {
		if !key.Allocated() {
			continue
		}
		title, err := s.resolveTitleAlias(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		links[key] = title
	}
	return links, nil
}

// queuedBefore lists a viewer's items with a queued action older than seq,
// and with arriving, those still being saved.
func (p *pendingWrites) queuedBefore(user int64, seq uint64, arriving bool) []core.RatingKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	var keys []core.RatingKey
	for k, w := range p.entries {
		if k.user == user && actionBefore(&w.progress, seq) != nil {
			keys = append(keys, k.key)
		}
	}
	if arriving {
		for _, a := range p.arriving {
			if a.key.user == user && !slices.Contains(keys, a.key.key) {
				keys = append(keys, a.key.key)
			}
		}
	}
	return keys
}

// actionBefore is the newest action of a chain older than seq.
func actionBefore(w *progressWrite, seq uint64) *progressWrite {
	for w != nil && w.seq >= seq {
		w = w.before
	}
	return w
}

// applyOlderLocked applies what is queued for these items before seq, so the
// actions of one title run in the order they were accepted, whichever keys
// they came under. Each step only looks further back, so it ends.
func (s *State) applyOlderLocked(ctx context.Context, user int64, keys []core.RatingKey, seq uint64) ([]Event, error) {
	var events []Event
	for _, key := range keys {
		w, ok := s.pending.snapshot(user, []core.RatingKey{key})[key]
		if !ok {
			continue
		}
		head := actionBefore(&w.progress, seq)
		if head == nil {
			continue
		}
		k := progressKey{user, key}
		applied, err := s.applyWatchChainLocked(ctx, k, *head, true)
		events = append(events, applied...)
		if err != nil {
			return events, err
		}
		s.pending.acknowledge(k, pendingWrite{progress: *head, received: head.at, kind: head.kind, seq: head.seq})
	}
	return events, nil
}

// inWatchOrder runs a direct write and, when it has to give way, applies the
// older writes and runs it again from the start.
func (s *State) inWatchOrder(ctx context.Context, user int64, write func() error) error {
	for attempt := 0; ; attempt++ {
		err := write()
		var order *watchOrderError
		if !errors.As(err, &order) || attempt == watchOrderAttempts {
			return err
		}
		if err := s.lockWrites(ctx); err != nil {
			return err
		}
		events, _, err := s.foldPendingWatchLocked(ctx, user, order.keys)
		s.unlockWrites()
		s.publishWatchEvents(ctx, events, false)
		if err != nil {
			return err
		}
	}
}
