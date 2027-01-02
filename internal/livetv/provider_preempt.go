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
	account := providerSourceID(c, src)
	if !wakingLive(ctx) {
		s.endLeftOn(ctx, account, c.ID)
	}
	s.recorder.letRecordingAsk(ctx, account)
	if err := s.keptForRecording(ctx, c.ID, account); err != nil {
		return err
	}
	try := admit
	admit = func(ctx context.Context) error {
		return s.tryProviderAfterDVRWindow(ctx, account, try)
	}
	err := admit(ctx)
	for errors.Is(err, ErrProviderBusy) && account != "" && s.makeRoom(ctx, need{account: account, channel: c.ID}) {
		err = admit(ctx)
	}
	if !errors.Is(err, ErrProviderBusy) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if wakingLive(ctx) || ctx.Value(dvrTuneKey{}) != nil {
		return err
	}
	entry, lookupErr := s.sourceEntry(ctx, account)
	if account != "" {
		defer s.inputRelay.taps.preferViewer(account)()
	}
	until, several := ctx.Value(providerWaitKey{}).(time.Time)
	if several && until.IsZero() {
		return err
	}
	if errors.Is(err, ErrProviderBusy) && lookupErr == nil && entry.slotWait > 0 {
		budget := entry.slotWait
		if several {
			budget = min(budget, time.Until(until))
		}
		left, end := patienceOf(ctx).begin()
		err = s.providerWait.wait(ctx, account, min(budget, left), err, admit)
		end()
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
func (s *Service) awaitFreeSource(ctx context.Context, c Channel, srcs []StreamSource, admit func(context.Context, int) error) (index int, err error) {
	busy := ErrProviderBusy
	// Who waits in vain is told of the account that is full, which need not be the one the
	// channel asks first: that input may not even have got as far as asking.
	defer func() {
		if err == busy && len(srcs) > 0 {
			err = &linesSaid{account: providerSourceID(c, srcs[0])}
		}
	}()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	try := admit
	admit = func(ctx context.Context, i int) error {
		return s.tryProviderAfterDVRWindow(ctx, providerSourceID(c, srcs[i]), func(ctx context.Context) error { return try(ctx, i) })
	}
	// Wakes cannot advertise a waiting viewer. The idle sweep uses that
	// signal to release polling plays for an ordinary press.
	if wakingLive(ctx) || ctx.Value(dvrTuneKey{}) != nil {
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
	if longest > 0 {
		for _, a := range accounts {
			if a.wait > 0 {
				turn, leave := s.providerWait.join(a.id)
				defer leave()
				a.turn = turn
			}
		}
		left, end := patienceOf(ctx).begin()
		defer end()
		wait, cancel := context.WithTimeout(ctx, min(longest, left))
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
		if ss.parked() || tx != nil && tx.previous[id] {
			continue
		}
		if !ss.mu.TryLock() { // nobody waits for one start with every channel's lock in hand
			continue
		}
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

// preemptIdleProvider ends the outputs that nobody watches and that hold a line of account,
// and reports whether it is worth asking again: a line came free, or the press has waited.
func (s *Service) preemptIdleProvider(ctx context.Context, account, exceptChannel string) bool {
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
	var ending []*closing
	for b, key := range r.retiring {
		if channels[key.channelID] {
			ending = append(ending, r.retireLocked(b, key))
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
			ending = append(ending, r.retireLocked(b, key))
		}
		b.mu.Unlock()
	}
	r.mu.Unlock()
	return awaitClosing(ctx, ending)
}
