package state

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

// pendingWrites serializes and coalesces watch changes by viewer and item.
// It is used for standalone SQLite, where another writer can hold the gate
// long enough to outlive a player's final request.
const pendingCapacity = 4096

// pendingDiskRetry is how often a write is tried again that the disk refused.
const pendingDiskRetry = 5 * time.Second

const (
	// pendingTurn is how long a write may take once it has the writer. It is there
	// for a disk that never answers. While it waits for the writer it keeps its
	// place in the line, however long that is: it used to have a quarter of a second
	// for both together, and beside a sync on a slow disk no attempt could end. What
	// people had watched and rated stayed in memory for twelve minutes.
	pendingTurn = 30 * time.Second
	// pendingTogether is how many entries that waited are written in one transaction.
	pendingTogether = 50
	// pendingHold is how long they may hold the writer before the rest gets in line
	// again. On a slow disk each reads its pages while others wait, and fifty would
	// not be done within pendingTurn: all would be undone, and the same fifty tried
	// again without an end.
	pendingHold = 500 * time.Millisecond
	// pendingStands is how long the worker stands in the line before others hand it
	// their marks at once: they would wait behind it.
	pendingStands = 100 * time.Millisecond
)

type pendingWrite struct {
	progress progressWrite
	received time.Time
	kind     watchActionKind
	seq      uint64
	rating   float64 // of watchRating
	cleared  bool
	exact    bool           // the same rating again changes nothing
	hide     bool           // of watchRestore and watchRestoreDismissed: take it off instead
	item     core.RatingKey // what was taken off, where the entry is its show's
	about    string         // of a list (ListChange.Note)
	put      time.Time      // when it came here
	note     noteState      // in the notebook
}
type pendingFence struct {
	done      chan struct{}
	remaining int
	err       error
}

type pendingWrites struct {
	fences  map[int64]*pendingFence
	retired map[int64]struct{}
	mu      sync.Mutex
	entries map[progressKey]pendingWrite
	turns   map[progressKey]chan struct{} // whose own kinds are being written directly
	held    map[int64][]time.Time         // viewers of whom nothing newer than one of these is written for now
	mark    notebookMark                  // the last the database has
	book    atomic.Pointer[notebook]
	work    lifecycle.Activity
	seq     uint64
	closed  bool
	refused bool // the disk refused the last attempt
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	attempt context.Context // of all attempts; ends when close gives up
	giveUp  context.CancelFunc
	stands  atomic.Int64 // since when the worker waits for the writer, 0 if it doesn't
	limit   time.Duration
	hold    time.Duration
	s       *State
}

func newPendingWrites(s *State) *pendingWrites {
	p := idlePendingWrites(s)
	go p.run()
	return p
}

func idlePendingWrites(s *State) *pendingWrites {
	// Pending revisions may be embedded in durable row views. Start each
	// queue with a fresh sequence range so a crash cannot revive an old one.
	p := &pendingWrites{s: s, seq: uint64(time.Now().UnixNano()), entries: make(map[progressKey]pendingWrite), wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	p.limit, p.hold = pendingTurn, pendingHold
	p.attempt, p.giveUp = context.WithCancel(context.Background())
	return p
}
func (p *pendingWrites) put(k progressKey, w pendingWrite) (bool, error) {
	p.s.lastSave.Store(time.Now().UnixNano())
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.putLocked(k, w)
}

// putAll puts changes of one viewer, all or none.
func (p *pendingWrites) putAll(keys []progressKey, writes []pendingWrite) (accepted []bool, err error) {
	p.s.lastSave.Store(time.Now().UnixNano())
	p.mu.Lock()
	defer p.mu.Unlock()
	fresh := 0
	for _, k := range keys {
		if _, ok := p.entries[k]; !ok {
			fresh++
		}
	}
	if len(p.entries)+fresh > pendingCapacity {
		return nil, errPendingFull
	}
	for i, k := range keys {
		// What refuses one refuses the first.
		ok, err := p.putLocked(k, writes[i])
		if err != nil {
			return nil, err
		}
		accepted = append(accepted, ok)
	}
	return accepted, nil
}

var errPendingFull = errors.New("state: pending watch writes full")

func (p *pendingWrites) putLocked(k progressKey, w pendingWrite) (bool, error) {
	if _, retired := p.retired[k.user]; retired {
		return false, core.ErrUnauthorized
	}
	if p.fences[k.user] != nil {
		return false, core.ErrNotAvailable
	}
	if p.closed {
		return false, errors.New("state: pending writes closed")
	}
	old, ok := p.entries[k]
	if !ok && len(p.entries) >= pendingCapacity {
		p.s.log.Warn("state: pending watch writes full", "capacity", pendingCapacity)
		return false, errPendingFull
	}
	if w.progress.at.IsZero() {
		w.progress.at = p.s.now().UTC()
	}
	w.progress.kind = w.kind
	w.received = w.progress.at
	if ok {
		if w.received.Before(old.received) {
			return false, nil
		}
		if k.own == "" {
			var keep bool
			w.progress, keep = mergePendingWatch(old.progress, w.progress, p.s.ResumeAfter())
			if !keep {
				return false, nil
			}
		}
	}
	p.seq++
	w.seq, w.put = p.seq, time.Now()
	p.watchNotebook()
	if w.progress.manual() || k.onHome() {
		w.progress.membershipSeq = p.seq
	}
	if !ok {
		p.work.Add()
	}
	p.entries[k] = w
	p.s.gen.Add(1)
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return true, nil
}

// FenceViewerWrites closes admission for both viewers and waits for the queue
// worker to persist their accepted writes. An aborted change reopens admission.
func (s *State) FenceViewerWrites(ctx context.Context, from, into int64) (func(bool), error) {
	if s.pending == nil {
		return func(bool) {}, nil
	}
	p := s.pending
	p.mu.Lock()
	if p.fences[from] != nil || into != 0 && p.fences[into] != nil {
		p.mu.Unlock()
		return nil, core.ErrNotAvailable
	}
	if p.fences == nil {
		p.fences = make(map[int64]*pendingFence)
	}
	fence := &pendingFence{done: make(chan struct{})}
	p.fences[from] = fence
	if into != 0 {
		p.fences[into] = fence
	}
	for k := range p.entries {
		if p.fences[k.user] == fence {
			fence.remaining++
		}
	}
	if fence.remaining == 0 {
		close(fence.done)
	}
	p.mu.Unlock()
	release := func(committed bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.fences, from)
		delete(p.fences, into)
		if committed {
			if p.retired == nil {
				p.retired = make(map[int64]struct{})
			}
			p.retired[from] = struct{}{}
		}
	}
	select {
	case <-fence.done:
		if fence.err == nil {
			return release, nil
		}
		release(false)
		return nil, fence.err
	case <-ctx.Done():
		release(false)
		return nil, ctx.Err()
	case <-p.stop:
		release(false)
		return nil, core.ErrNotAvailable
	}
}

func (p *pendingWrites) acknowledgeFenceLocked(user int64) {
	if fence := p.fences[user]; fence != nil {
		fence.remaining--
		if fence.remaining == 0 && fence.err == nil {
			close(fence.done)
		}
	}
}

func (p *pendingWrites) snapshot(user int64, keys []core.RatingKey) map[core.RatingKey]pendingWrite {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[core.RatingKey]pendingWrite)
	for _, key := range keys {
		if w, ok := p.entries[progressKey{user: user, key: key}]; ok {
			out[key] = w
		}
	}
	return out
}

// diskRefuses reports that the disk took no write at the last attempt. A mark is
// written at once then, so that the app learns whether it is saved. Progress is
// still held: playback goes on, and the next report replaces it.
func (p *pendingWrites) diskRefuses() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused
}

func (p *pendingWrites) setDiskRefuses(err error) {
	p.mu.Lock()
	changed := p.refused != (err != nil)
	p.refused = err != nil
	held := len(p.entries)
	p.mu.Unlock()
	switch {
	case changed && err != nil:
		p.s.log.Error("state: the disk takes no watch writes; keeping them until it does", "held", held, "err", err)
	case changed:
		p.s.log.Info("state: the disk takes watch writes again")
	}
}

// room reports whether n more marks can wait here.
func (p *pendingWrites) room(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && !p.refused && len(p.entries)+n <= pendingCapacity
}

func (p *pendingWrites) userKeys(user int64) []core.RatingKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	var keys []core.RatingKey
	for k := range p.entries {
		if k.user == user && k.own == "" {
			keys = append(keys, k.key)
		}
	}
	return keys
}
func (p *pendingWrites) next() (progressKey, pendingWrite, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var key progressKey
	var w pendingWrite
	found := false
	for k, v := range p.entries {
		if !found || v.seq < w.seq {
			key, w, found = k, v, true
		}
	}
	return key, w, found
}

// standsInLine reports that the worker has been waiting for the writer for a while.
func (p *pendingWrites) standsInLine() bool {
	since := p.stands.Load()
	return since != 0 && time.Since(time.Unix(0, since)) >= pendingStands
}

// oldest returns the entries that waited longest and can be written.
func (p *pendingWrites) oldest(n int) (keys []progressKey, writes []pendingWrite) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, w := range p.entries {
		if k.own == "" && slices.ContainsFunc(p.held[k.user], w.progress.at.After) {
			continue
		}
		if list, _, ok := k.list(); ok && p.s.listStore(list) == nil {
			continue
		}
		if k.own != watchRestoreDismissed || p.s.changeDismissed.Load() != nil {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b progressKey) int { return cmp.Compare(p.entries[a].seq, p.entries[b].seq) })
	keys = keys[:min(n, len(keys))]
	for _, k := range keys {
		writes = append(writes, p.entries[k])
	}
	return keys, writes
}

// holdBack keeps what a viewer watches after at from being written until it is released.
// A stop waits for that, too (close).
func (p *pendingWrites) holdBack(user int64, at time.Time) (release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held == nil {
		p.held = make(map[int64][]time.Time)
	}
	p.held[user] = append(p.held[user], at)
	return func() {
		p.mu.Lock()
		if i := slices.Index(p.held[user], at); i >= 0 {
			p.held[user] = slices.Delete(p.held[user], i, i+1)
		}
		if len(p.held[user]) == 0 {
			delete(p.held, user)
		}
		p.mu.Unlock()
		p.signal()
	}
}

// forgetWatched commits tx, which has cleared what a viewer watched up to at, and
// leaves of what waits only what is newer. The caller holds the lock of watch writes.
func (p *pendingWrites) forgetWatched(ctx context.Context, tx *sql.Tx, user int64, at time.Time) error {
	if p == nil {
		return tx.Commit()
	}
	var keys []progressKey
	var writes []pendingWrite
	p.mu.Lock()
	for k, w := range p.entries {
		// What is only newer stays as it is, also in the notebook.
		if k.user == user && k.own == "" && len(watchActions(&w.progress, at)) < len(watchActions(&w.progress, time.Time{})) {
			keys, writes = append(keys, k), append(writes, w)
		}
	}
	p.mu.Unlock()
	settled, err := p.settle(ctx, tx, keys, writes)
	if err != nil {
		return err
	}
	err = tx.Commit()
	settled(err == nil)
	if err != nil {
		return err
	}
	for _, k := range keys {
		p.acknowledge(k, pendingWrite{progress: progressWrite{at: at}})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range keys {
		w, ok := p.entries[k]
		switch {
		case !ok:
		case !w.progress.at.After(at):
			delete(p.entries, k)
			p.work.Done()
			p.acknowledgeFenceLocked(k.user)
		default:
			// The notebook has it with what is gone.
			p.seq++
			w.seq, w.note = p.seq, noteNone
			p.entries[k] = w
			p.watchNotebook()
		}
	}
	return nil
}

// turn is the context of one attempt: it waits for the writer as long as that
// takes and has pendingTurn from then on.
func (p *pendingWrites) turn(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(store.WithSQLiteWriterTurn(ctx))
	limit := time.AfterFunc(math.MaxInt64, func() { cancel(context.DeadlineExceeded) })
	p.stands.Store(time.Now().UnixNano())
	return context.WithValue(ctx, watchWriteBeganKey{}, func() bool {
			p.stands.Store(0)
			return limit.Reset(p.limit)
		}), func() {
			p.stands.Store(0)
			limit.Stop()
			cancel(nil)
		}
}

// applyTogether writes the entries that waited longest in one transaction and takes them
// off the queue: as many as get done in pendingHold and at least one. With an error it
// returns the entry that has it, if any was tried.
func (p *pendingWrites) applyTogether(ctx context.Context) (failed progressKey, of pendingWrite, err error) {
	s := p.s
	if err := s.lockWrites(ctx); err != nil {
		return failed, of, err
	}
	// Read under the lock: one that waited for it may have been cleared meanwhile.
	keys, writes := p.oldest(pendingTogether)
	var written int
	var events []Event
	defer func() {
		s.unlockWrites()
		if written > 0 {
			s.publishWatchEvents(ctx, events, false)
		}
	}()
	if len(keys) == 0 {
		return failed, of, nil
	}
	// The first of them stands for all in the accounts of who wrote.
	tx, err := s.db.BeginTx(writes[0].progress.attribution.WithContext(ctx), nil)
	if err != nil {
		return keys[0], writes[0], err
	}
	defer tx.Rollback()
	watchWriteBegan(ctx)
	began := time.Now()
	grouped := context.WithValue(ctx, watchGroupKey{}, &watchGroup{tx})
	done := 0
	for i, k := range keys {
		if i > 0 && time.Since(began) >= p.hold {
			break
		}
		var applied []Event
		if k.own == "" {
			applied, err = s.applyWatchChainLocked(grouped, k, writes[i].progress, true)
		} else if p.waits(k, writes[i].seq) {
			// Otherwise a newer one has been written, or waits.
			applied, err = s.applyOwnLocked(grouped, k, writes[i], true)
		}
		if err != nil {
			break
		}
		events = append(events, applied...)
		done++
	}
	if done == 0 {
		return keys[0], writes[0], err
	}
	settled, noteErr := p.settle(ctx, tx, keys[:done], writes[:done])
	if noteErr != nil {
		return keys[0], writes[0], noteErr
	}
	commitErr := tx.Commit()
	settled(commitErr == nil)
	if commitErr != nil {
		return keys[0], writes[0], commitErr
	}
	s.gen.Add(1) // somebody may have read between a part of it and the commit
	for i := range done {
		p.acknowledge(keys[i], writes[i])
	}
	written = done
	if err != nil {
		failed, of = keys[done], writes[done]
	}
	return failed, of, err
}

// apply writes one entry and leaves it here.
func (p *pendingWrites) apply(ctx context.Context, k progressKey, w pendingWrite) error {
	if err := p.s.lockWrites(ctx); err != nil {
		return err
	}
	var events []Event
	var err error
	if k.own != "" {
		if p.waits(k, w.seq) {
			events, err = p.s.applyOwnLocked(ctx, k, w, true)
		}
	} else if now, waits := p.snapshot(k.user, []core.RatingKey{k.key})[k.key]; waits {
		// As it waits now: some of it may have been cleared meanwhile.
		events, err = p.s.applyWatchChainLocked(ctx, k, now.progress, true)
	}
	p.s.unlockWrites()
	p.s.publishWatchEvents(ctx, events, false)
	return err
}

func (p *pendingWrites) remove(k progressKey, seq uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w, ok := p.entries[k]; ok && w.seq == seq {
		delete(p.entries, k)
		p.work.Done()
		p.acknowledgeFenceLocked(k.user)
	}
}

// A producer can extend the chain while its former head is flushing.
// Keep only the newer actions in the queue, leaving read snapshots intact.
func (p *pendingWrites) acknowledge(k progressKey, applied pendingWrite) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, ok := p.entries[k]
	if !ok {
		return
	}
	if w.seq == applied.seq {
		delete(p.entries, k)
		p.work.Done()
		p.acknowledgeFenceLocked(k.user)
		return
	}
	actions := watchActions(w.progress.before, applied.progress.at)
	var before *progressWrite
	for i := len(actions) - 1; i >= 0; i-- {
		action := *actions[i]
		action.before = before
		before = &action
	}
	w.progress.before = before
	p.entries[k] = w
}

func (p *pendingWrites) run() {
	defer close(p.done)
	for {
		if keys, _ := p.oldest(1); len(keys) == 0 {
			// Nothing waits any more: a mark written directly took the last one along.
			p.setDiskRefuses(nil)
			ctx, cancel := p.turn(p.attempt)
			if err := p.settleRest(ctx); err != nil && p.attempt.Err() == nil {
				p.s.log.Debug("state: notebook: its lines stay for now", "err", err)
			}
			cancel()
			select {
			case <-p.stop:
				return
			case <-p.wake:
				continue
			}
		}
		ctx, cancel := p.turn(p.attempt)
		k, w, err := p.applyTogether(ctx)
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) && err != nil {
			err = context.DeadlineExceeded // it had the writer and did not end
		}
		cancel()
		if err == nil {
			p.setDiskRefuses(nil)
			continue
		}
		if p.attempt.Err() != nil {
			return // close gave up
		}
		retry := 100 * time.Millisecond
		held := store.IsDiskFailure(err)
		if held {
			p.setDiskRefuses(err)
			retry = pendingDiskRetry
		}
		if !store.IsWriteContention(err) {
			p.mu.Lock()
			current, queued := p.entries[k]
			if !queued {
				// A synchronous write already folded this queued action.
				p.mu.Unlock()
				continue
			}
			fence := p.fences[k.user]
			if fence != nil {
				if fence.err == nil {
					fence.err = err
					close(fence.done)
				}
			} else if current.seq == w.seq && !held {
				delete(p.entries, k)
				p.work.Done()
			}
			p.mu.Unlock()
			if fence == nil && !held {
				p.s.log.Warn("state: dropping watch write that cannot be applied", "user", k.user, "key", k.key, "kind", w.kind, "err", err)
				continue
			}
		}
		timer := time.NewTimer(retry)
		select {
		case <-p.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
func (p *pendingWrites) close(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.stop)
	}
	p.mu.Unlock()
	// App shutdown can seal and drain before State.Close runs. If the
	// worker already stopped, an expired deadline still permits an empty
	// queue to close successfully.
	select {
	case <-p.done:
	default:
		select {
		case <-p.done:
		case <-ctx.Done():
			p.giveUp()
			<-p.done // the database may be closed next
			p.s.log.Warn("state: pending watch writes could not be flushed", "err", ctx.Err())
			return ctx.Err()
		}
	}
	for {
		// Asked first: a clearing that ends in between leaves a signal, and what it held
		// back is seen the next time round.
		p.mu.Lock()
		held := len(p.held) != 0 && len(p.entries) != 0
		p.mu.Unlock()
		keys, _ := p.oldest(1)
		if len(keys) == 0 && held {
			// A history is being cleared: what came after it is written after it.
			select {
			case <-p.wake:
				continue
			case <-ctx.Done():
				p.s.log.Warn("state: pending watch writes could not be flushed", "err", ctx.Err())
				return ctx.Err()
			}
		}
		if len(keys) == 0 {
			if err := p.settleRest(ctx); err != nil {
				p.s.log.Debug("state: notebook: its lines stay", "err", err)
			}
			return nil
		}
		k, w, err := p.applyTogether(ctx)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			err = ctx.Err() // the transaction ended with it, whatever it says
		}
		if ctx.Err() != nil || store.IsWriteContention(err) || store.IsDiskFailure(err) {
			p.s.log.Warn("state: pending watch writes could not be flushed", "err", err)
			return err
		}
		p.s.log.Warn("state: dropping watch write that cannot be applied", "user", k.user, "key", k.key, "kind", w.kind, "err", err)
		p.remove(k, w.seq)
	}
}
func sortPendingStatuses(statuses []core.WatchStatus) {
	sort.SliceStable(statuses, func(i, j int) bool {
		if statuses[i].LastViewedAt.Equal(statuses[j].LastViewedAt) {
			return statuses[i].UpdatedAt.After(statuses[j].UpdatedAt)
		}
		return statuses[i].LastViewedAt.After(statuses[j].LastViewedAt)
	})
}
