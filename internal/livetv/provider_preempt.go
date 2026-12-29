package livetv

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

// providerWaitKey says how long a tune that knows several inputs may wait for a
// place at one of them: until the time it holds, or, when that is zero, not at all,
// because the others haven't been asked yet.
type providerWaitKey struct{}

// withProviderCapacity admits a viewer without holding the queue during
// media startup. Background recovery only attempts immediate acquisition.
func (s *Service) withProviderCapacity(ctx context.Context, c Channel, src StreamSource, admit func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := admit(ctx)
	viewer := ctx.Value(deviceSwitchKey{}) != nil
	for errors.Is(err, ErrProviderBusy) && ctx.Err() == nil && s.yieldPaused(providerSourceID(c, src), c.ID, viewer) {
		err = admit(ctx)
	}
	if !errors.Is(err, ErrProviderBusy) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ctx.Value(dvrTuneKey{}) != nil {
		return err
	}
	account := providerSourceID(c, src)
	entry, lookupErr := s.sourceEntry(ctx, account)
	if account != "" {
		defer s.inputRelay.taps.preferViewer(account)()
	}
	tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch)
	if tx != nil && account != "" && tx.dropPrevious(ctx, account) {
		err = admit(ctx)
	}
	if errors.Is(err, ErrProviderBusy) && ctx.Err() == nil && s.preemptIdleProvider(account, c.ID) {
		err = admit(ctx)
	}
	until, several := ctx.Value(providerWaitKey{}).(time.Time)
	if several && until.IsZero() {
		return err
	}
	// No recording is stopped for a place that is just getting free.
	if errors.Is(err, ErrProviderBusy) && account != "" && lookupErr == nil && tx != nil && !s.roomSoon(account) &&
		tx.yieldRecording(ctx, viewerCapacity{account: account, entry: entry}) {
		err = admit(ctx)
	}
	if errors.Is(err, ErrProviderBusy) && lookupErr == nil && entry.slotWait > 0 {
		budget := entry.slotWait
		if several {
			budget = min(budget, time.Until(until))
		}
		err = s.providerWait.wait(ctx, account, budget, err, admit)
	}
	if errors.Is(err, ErrProviderBusy) && entry.limit > 0 {
		used := max(s.inputRelay.taps.inUse(account), entry.limit)
		s.emitProviderLimitReached(account, used, entry.limit, c.ID)
	}
	return err
}

// longestSlotWait is how long a tune waits for a place at any of these inputs.
func (s *Service) longestSlotWait(ctx context.Context, c Channel, srcs []StreamSource) time.Duration {
	var longest time.Duration
	for _, src := range srcs {
		if entry, err := s.sourceEntry(ctx, providerSourceID(c, src)); err == nil {
			longest = max(longest, entry.slotWait)
		}
	}
	return longest
}

// awaitFreeSource is for a tune that found every input it could play full. It waits
// once for all of them, takes the first that gets a place, and returns its index.
func (s *Service) awaitFreeSource(ctx context.Context, c Channel, srcs []StreamSource, admit func(context.Context, int) error) (int, error) {
	busy := ErrProviderBusy
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if ctx.Value(dvrTuneKey{}) != nil {
		return -1, busy
	}
	type account struct {
		id    string
		entry authEntry
		turn  <-chan struct{}
		wait  time.Duration
	}
	accounts := map[string]*account{}
	of := make([]*account, len(srcs))
	var longest time.Duration
	for i, src := range srcs {
		id := providerSourceID(c, src)
		if accounts[id] == nil {
			a := &account{id: id}
			if entry, err := s.sourceEntry(ctx, id); err == nil {
				a.entry, a.wait = entry, entry.slotWait
			}
			if id != "" {
				defer s.inputRelay.taps.preferViewer(id)()
			}
			longest = max(longest, a.wait)
			accounts[id] = a
		}
		of[i] = accounts[id]
	}
	if tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch); tx != nil {
		for i, a := range of {
			// No recording is stopped for a place that is just getting free.
			if a.id == "" || s.roomSoon(a.id) || !tx.yieldRecording(ctx, viewerCapacity{account: a.id, entry: a.entry}) {
				continue
			}
			if err := admit(ctx, i); !errors.Is(err, busy) {
				return i, err
			}
		}
	}
	if longest > 0 {
		for _, a := range accounts {
			if a.wait > 0 {
				turn, leave := s.providerWait.join(a.id)
				defer leave()
				a.turn = turn
			}
		}
		wait, cancel := context.WithTimeout(ctx, longest)
		defer cancel()
		started := time.Now()
		tick := time.NewTicker(providerWaitTick)
		defer tick.Stop()
		for wait.Err() == nil {
			for i, a := range of {
				if a.turn == nil || time.Since(started) > a.wait {
					continue
				}
				select {
				case <-a.turn:
				default:
					continue
				}
				if err := admit(wait, i); !errors.Is(err, busy) {
					if err == nil || wait.Err() == nil {
						return i, err
					}
					break
				}
			}
			select {
			case <-tick.C:
			case <-wait.Done():
			}
		}
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
	}
	for _, a := range accounts {
		if a.entry.limit > 0 {
			s.emitProviderLimitReached(a.id, max(s.inputRelay.taps.inUse(a.id), a.entry.limit), a.entry.limit, c.ID)
		}
	}
	return -1, busy
}

// runningFirst puts inputs of the channel that already play for somebody else before
// the others when their provider counts connections: joining one takes no new place.
func (s *Service) runningFirst(ctx context.Context, c Channel, srcs []StreamSource) []StreamSource {
	if len(srcs) < 2 {
		return srcs
	}
	tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch)
	running := map[string]bool{}
	s.mu.Lock()
	for id, ss := range s.sessions {
		// Somebody who tunes again may be leaving a bad input.
		if tx != nil && tx.previous[id] {
			continue
		}
		ss.mu.Lock()
		if ss.info.Channel.ID == c.ID && ss.ready && !ss.closed && ss.catchUp == nil {
			running[ss.info.ActiveSourceID] = true
		}
		ss.mu.Unlock()
	}
	s.mu.Unlock()
	var first, rest []StreamSource
	for _, src := range srcs {
		if running[src.ID] && !(c.OwnerStreamSources && s.sourceStopped(c.ID, src)) {
			if entry, err := s.sourceEntry(ctx, providerSourceID(c, src)); err == nil && entry.limit > 0 {
				first = append(first, src)
				continue
			}
		}
		rest = append(rest, src)
	}
	return append(first, rest...)
}

const providerWaitTick = 75 * time.Millisecond

type providerWaitQueue struct {
	mu      sync.Mutex
	sources map[string]*list.List
}

// join queues for a place at a provider: turn closes when this one is next.
func (q *providerWaitQueue) join(account string) (turn <-chan struct{}, leave func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	queue := q.sources[account]
	if queue == nil {
		if q.sources == nil {
			q.sources = map[string]*list.List{}
		}
		queue = list.New()
		q.sources[account] = queue
	}
	mine := make(chan struct{})
	elem := queue.PushBack(mine)
	if queue.Front() == elem {
		close(mine)
	}
	return mine, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		head := queue.Front() == elem
		queue.Remove(elem)
		if next := queue.Front(); next == nil {
			delete(q.sources, account)
		} else if head {
			close(next.Value.(chan struct{}))
		}
	}
}

// Only the head retries. Periodic retries also notice durable login slots
// released by another process, which cannot signal this in-memory queue.
func (q *providerWaitQueue) wait(ctx context.Context, account string, budget time.Duration, busy error, admit func(context.Context) error) error {
	wait, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	turn, leave := q.join(account)
	defer leave()
	select {
	case <-turn:
	case <-wait.Done():
	}
	tick := time.NewTicker(providerWaitTick)
	defer tick.Stop()
	for wait.Err() == nil {
		if err := admit(wait); !errors.Is(err, ErrProviderBusy) {
			if err == nil || wait.Err() == nil {
				return err
			}
			break
		}
		select {
		case <-tick.C:
		case <-wait.Done():
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return busy
}

func (s *Service) preemptIdleProvider(account, exceptChannel string) bool {
	if account == "" {
		return false
	}
	// Inspect only current provider reservations, never the library/lineup.
	s.mu.Lock()
	channels := map[string]bool{}
	for _, channel := range s.broadcastProviders[account] {
		if channel != exceptChannel {
			channels[channel] = true
		}
	}
	s.mu.Unlock()
	r := &s.broadcasts
	r.mu.Lock()
	waiting := map[*broadcast]bool{}
	for b, key := range r.retiring {
		if channels[key.channelID] {
			waiting[b] = true
		}
	}
	for key, b := range r.outputs {
		if !channels[key.channelID] {
			continue
		}
		b.mu.Lock()
		// A new output is awaiting its first viewer. Only previously attached
		// outputs qualify for preemption, even immediately after detachment.
		if b.viewers == 0 && b.attaching == 0 && b.hadViewer && !b.closed {
			b.closed = true
			b.cancel()
			delete(r.outputs, key)
			if r.retiring == nil {
				r.retiring = map[*broadcast]broadcastKey{}
			}
			r.retiring[b] = key
			waiting[b] = true
		}
		b.mu.Unlock()
	}
	r.mu.Unlock()
	for b := range waiting {
		b.close()
		r.mu.Lock()
		delete(r.retiring, b)
		r.mu.Unlock()
	}
	return len(waiting) > 0
}
