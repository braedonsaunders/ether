package state

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

// pendingWrites serializes and coalesces watch changes by viewer and item.
// It is used for standalone SQLite, where another writer can hold the gate
// long enough to outlive a player's final request. For a database file, an
// entry is only accepted once it is saved in the watch journal.
const (
	pendingCapacity = 4096
	// pendingJournalRows bounds what the journal holds: every retained
	// action, and applied ones that are not retired yet.
	pendingJournalRows = 4 * pendingCapacity

	// The worker reopens a journal that failed to open, backing off
	// between these.
	journalReopenMin = time.Second
	journalReopenMax = time.Minute
	retireBatch      = 256
	// Receipts make retiring late safe, so let a burst share its syncs.
	retireLinger     = time.Second
	retireRetryDelay = 5 * time.Second
	applyRetryMin    = time.Second
	applyRetryMax    = time.Minute
)

type pendingWrite struct {
	progress progressWrite
	received time.Time
	kind     watchActionKind
	seq      uint64
}
type pendingFence struct {
	done      chan struct{}
	remaining int
	err       error
}

// admission is one put waiting to be merged and saved.
type admission struct {
	key      progressKey
	write    pendingWrite
	done     chan struct{}
	accepted bool
	err      error
}

type applyRetry struct {
	at       time.Time
	failures int
}

type pendingWrites struct {
	fences  map[int64]*pendingFence
	retired map[int64]struct{}
	mu      sync.Mutex
	entries map[progressKey]pendingWrite
	retry   map[progressKey]applyRetry
	work    lifecycle.Activity
	seq     uint64
	closed  bool
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	s       *State

	// admit is held while a batch of arrivals is merged and saved, so
	// merges happen in arrival order while mu stays free for readers.
	admit    sync.Mutex
	arriving []*admission

	// file is the main database, "" when it is in memory. Its journal is
	// opened under admit; journalErr is why there is none, and journalNext
	// when to try again.
	file         string
	journal      *watchJournal
	journalErr   error
	journalNext  time.Time
	journalFails int
	// unsure follows a failed save, which may or may not have reached the
	// disk. The journal is rewritten from the queue before it is used again.
	unsure bool
	// held are the actions saved in the journal, true once they are
	// committed to the main database (or refused for good) and listed in
	// applied. floor is the oldest one: receipts below it guard nothing.
	held          map[uint64]bool
	applied       []uint64
	floor, pruned uint64
	retiring      sync.Mutex
	// waiting keeps writes unapplied until StartWatchReplay, whether they
	// are recovered at the start or by a later attempt.
	waiting bool
}

func newPendingWrites(s *State, hold bool) *pendingWrites {
	// Pending revisions may be embedded in durable row views. Start each
	// queue with a fresh sequence range so a crash cannot revive an old one.
	// Recovered writes keep their revision: they are the same writes.
	p := &pendingWrites{s: s, seq: uint64(time.Now().UnixNano()), entries: make(map[progressKey]pendingWrite),
		retry: make(map[progressKey]applyRetry), held: make(map[uint64]bool),
		wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}), waiting: hold}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p.openJournal(ctx)
	return p
}

func (p *pendingWrites) journalFailed(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delay := min(journalReopenMin<<min(p.journalFails, 10), journalReopenMax)
	p.journalFails++
	p.journalErr, p.journalNext = err, time.Now().Add(delay)
	p.s.log.Error("state: watch changes are refused until they can be saved", "retry", delay, "err", err)
}

// openJournal runs before the queue is shared, or under admit.
func (p *pendingWrites) openJournal(ctx context.Context) {
	file, err := store.SQLiteFile(ctx, p.s.db)
	if err != nil {
		p.journalFailed(err)
		return
	}
	p.mu.Lock()
	p.file, p.journalErr = file, nil
	p.mu.Unlock()
	if file == "" {
		return
	}
	journal, rows, setAside, err := openWatchJournal(ctx, p.s.db, file)
	if setAside != nil {
		p.s.log.Error("state: set aside a watch journal that cannot be used; changes only it held are not applied",
			"path", file+store.WatchJournalSuffix+".unusable", "err", setAside)
	}
	if err == nil && rows.unreadable != 0 {
		p.s.log.Error("state: some accepted watch changes cannot be read and are not applied",
			"path", file+store.WatchJournalSuffix, "rows", rows.unreadable)
	}
	var receipts map[progressKey]uint64
	var newest uint64
	if err == nil {
		if receipts, newest, err = watchReceipts(ctx, p.s.db); err != nil {
			_ = journal.db.Close()
		}
	}
	if err != nil {
		p.journalFailed(err)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.journal, p.journalErr, p.journalFails = journal, nil, 0
	// An older receipt must never cover a new action, even after the
	// system clock went back.
	p.seq = max(p.seq, newest)
	for _, w := range rows.held {
		p.seq = max(p.seq, w.seq)
		p.held[w.seq] = w.seq <= receipts[w.key]
		if p.held[w.seq] {
			p.applied = append(p.applied, w.seq)
			continue
		}
		// Rows are the retained chain in order: link them, never merge.
		if old, ok := p.entries[w.key]; ok {
			w.action.before = &old.progress
		} else {
			p.work.Add()
		}
		p.entries[w.key] = pendingWrite{progress: w.action, received: w.action.at, kind: w.action.kind, seq: w.seq}
	}
	p.updateFloorLocked()
	if n := len(p.entries); n != 0 {
		p.s.log.Info("state: recovered accepted watch changes", "titles", n)
		p.s.gen.Add(1)
		p.notify()
	}
}

// durable reports whether accepted writes are saved in a journal. It stays
// true after the journal closes: what it still holds needs its receipts.
func (p *pendingWrites) durable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.file != ""
}

// unavailable is why new writes are refused, nil when they are not.
func (p *pendingWrites) unavailable() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.journalErr
}

func (p *pendingWrites) updateFloorLocked() {
	p.floor = p.seq + 1
	for seq := range p.held {
		p.floor = min(p.floor, seq)
	}
}

// StartWatchReplay lets the queue apply writes held by HoldWatchReplay.
func (s *State) StartWatchReplay() {
	if s == nil || s.pending == nil {
		return
	}
	s.pending.mu.Lock()
	s.pending.waiting = false
	s.pending.mu.Unlock()
	s.pending.notify()
}

func (p *pendingWrites) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// put merges a write into the queue and returns once it is saved. Callers
// that arrive during a save share the next one. It takes no context: a
// player that hung up after its last report still expects it to count.
func (p *pendingWrites) put(k progressKey, w pendingWrite) (bool, error) {
	accepted, _, err := p.submit(k, w)
	return accepted, err
}

// submit is put, and also reports the time the write was given. Arrival
// order decides: a title's writes get increasing times (see watchFloors).
func (p *pendingWrites) submit(k progressKey, w pendingWrite) (bool, time.Time, error) {
	a := &admission{key: k, write: w, done: make(chan struct{})}
	p.mu.Lock()
	at := w.progress.at
	if at.IsZero() {
		at = p.s.now().UTC()
	}
	if last := p.latestLocked(k); !last.IsZero() && !at.After(last) {
		at = last.Add(time.Nanosecond)
	}
	a.write.progress.at = at
	p.arriving = append(p.arriving, a)
	p.mu.Unlock()
	p.admit.Lock()
	p.admitArrivals() // nothing to do when the previous save included it
	p.admit.Unlock()
	return a.accepted, a.write.progress.at, a.err
}

func (p *pendingWrites) refusalLocked(user int64) error {
	if _, retired := p.retired[user]; retired {
		return core.ErrUnauthorized
	}
	if p.fences[user] != nil {
		return core.ErrNotAvailable
	}
	if p.closed {
		return errors.New("state: pending writes closed")
	}
	if p.journalErr != nil {
		return fmt.Errorf("%w: %w", errWatchNotDurable, p.journalErr)
	}
	return nil
}

// prepareJournal reopens a missing journal and settles a failed save. It
// runs under admit. now skips the delay between attempts to reopen.
func (p *pendingWrites) prepareJournal(now bool) error {
	p.mu.Lock()
	reopen := p.journalErr != nil && !p.closed && (now || !time.Now().Before(p.journalNext))
	unsure := p.unsure
	p.mu.Unlock()
	if reopen {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		p.openJournal(ctx)
		cancel()
	}
	if unsure {
		return p.rewriteJournal()
	}
	return nil
}

// admitArrivals admits the waiting writes with one save. If that fails, each
// is tried on its own: one that cannot be saved must not take others with
// it, nor suppress a report that only it had made redundant.
func (p *pendingWrites) admitArrivals() {
	p.mu.Lock()
	batch := slices.Clone(p.arriving)
	p.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	err := p.prepareJournal(false)
	var floors map[progressKey]time.Time
	if err == nil && p.unavailable() == nil {
		if floors, err = p.watchFloors(batch); err != nil {
			err = fmt.Errorf("reading the stored watch times: %w", err)
		}
	}
	if !p.admitBatch(batch, floors, err) && len(batch) > 1 && err == nil && !p.isUnsure() {
		for _, a := range batch {
			p.admitBatch([]*admission{a}, floors, p.prepareJournal(false))
		}
	}
	p.mu.Lock()
	p.arriving = slices.Delete(p.arriving, 0, len(batch))
	p.mu.Unlock()
	for _, a := range batch {
		close(a.done)
	}
	p.notify()
}

func (p *pendingWrites) isUnsure() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unsure
}

// admitBatch merges writes in order, saves what they changed in one commit,
// and only then makes them visible and accepted. It reports false when the
// save failed. unusable is why the journal cannot be written at all.
func (p *pendingWrites) admitBatch(batch []*admission, floors map[progressKey]time.Time, unusable error) bool {
	err := unusable
	p.mu.Lock()
	before := p.seq
	staged := make(map[progressKey]pendingWrite)
	var add []journaledWatch
	var drop []uint64
	created := 0
	for _, a := range batch {
		a.accepted = false
		if a.err = p.refusalLocked(a.key.user); a.err != nil {
			continue
		}
		old, ok := staged[a.key]
		if !ok {
			old, ok = p.entries[a.key]
		}
		if !ok && len(p.entries)+created >= pendingCapacity || p.journal != nil && len(p.held) >= pendingJournalRows {
			p.s.log.Warn("state: pending watch writes full", "capacity", pendingCapacity)
			a.err = errors.New("state: pending watch writes full")
			continue
		}
		floor := floors[a.key]
		if ok && old.progress.at.After(floor) {
			floor = old.progress.at
		}
		if !floor.IsZero() && !a.write.progress.at.After(floor) {
			a.write.progress.at = floor.Add(time.Nanosecond)
		}
		w := a.write
		w.progress.kind = w.kind
		w.received = w.progress.at
		if ok {
			var keep bool
			if w.progress, keep = mergePendingWatch(old.progress, w.progress, p.s.ResumeAfter()); !keep {
				continue
			}
		} else {
			created++
		}
		p.seq++
		w.seq, w.progress.seq = p.seq, p.seq
		if w.progress.manual() {
			w.progress.membershipSeq = p.seq
		}
		staged[a.key] = w
		a.accepted = true
		if p.journal != nil {
			add = append(add, journaledWatch{key: a.key, seq: w.seq, action: w.progress})
			p.held[w.seq] = false
			if ok && (w.progress.before == nil || w.progress.before.seq != old.seq) {
				drop = append(drop, old.seq) // coalesced into w
			}
		}
	}
	journal := p.journal
	p.mu.Unlock()

	if err == nil && len(add) != 0 {
		if err = journal.write(add, drop); err != nil {
			// The commit may still have reached the disk. Remove these
			// writes before answering, so that a refusal is one: a write
			// left behind would be applied after a restart.
			p.mu.Lock()
			p.unsure = true
			p.mu.Unlock()
			if unsettled := p.rewriteJournal(); unsettled != nil {
				err = fmt.Errorf("%w: %w", errWatchUnconfirmed, errors.Join(err, unsettled))
			}
		}
	}

	p.mu.Lock()
	if err != nil {
		p.s.log.Error("state: could not save watch changes", "err", err)
		for _, a := range batch {
			// A write merged into a staged one shares its fate.
			if _, ok := staged[a.key]; ok && a.err == nil {
				a.accepted, a.err = false, fmt.Errorf("%w: %w", errWatchNotDurable, err)
			}
		}
		clear(staged)
	} else {
		for _, seq := range drop {
			delete(p.held, seq)
		}
	}
	for k, w := range staged {
		// The worker may have applied older actions during the save.
		oldest := before + 1
		if current, ok := p.entries[k]; ok {
			for action := &current.progress; action != nil; action = action.before {
				oldest = min(oldest, action.seq)
			}
		} else {
			p.work.Add()
		}
		w.progress.before = retainActions(w.progress.before, func(action *progressWrite) bool { return action.seq >= oldest })
		p.entries[k] = w
		delete(p.retry, k)
	}
	if len(staged) != 0 {
		p.s.gen.Add(1)
	}
	p.mu.Unlock()
	return err == nil
}

// rewriteJournal makes the journal hold exactly the queued actions. It runs
// under admit, so nothing else is being saved.
func (p *pendingWrites) rewriteJournal() error {
	p.retiring.Lock()
	defer p.retiring.Unlock()
	p.mu.Lock()
	var rows []journaledWatch
	held := make(map[uint64]bool)
	for k, w := range p.entries {
		for action := &w.progress; action != nil; action = action.before {
			rows = append(rows, journaledWatch{key: k, seq: action.seq, action: *action})
			held[action.seq] = false
		}
	}
	journal := p.journal
	p.mu.Unlock()
	if journal == nil {
		return errWatchNotDurable
	}
	if err := journal.rewrite(rows); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Some of these may have been applied since.
	p.applied = slices.DeleteFunc(p.applied, func(seq uint64) bool {
		_, saved := held[seq]
		return !saved
	})
	for _, seq := range p.applied {
		held[seq] = true
	}
	p.held, p.unsure = held, false
	p.updateFloorLocked()
	return nil
}

// retainActions copies the newest actions of a chain that keep accepts.
func retainActions(w *progressWrite, keep func(*progressWrite) bool) *progressWrite {
	var actions []*progressWrite
	for ; w != nil && keep(w); w = w.before {
		actions = append(actions, w)
	}
	var before *progressWrite
	for i := len(actions) - 1; i >= 0; i-- {
		action := *actions[i]
		action.before = before
		before = &action
	}
	return before
}

// readable reports an error while the journal cannot be read.
func (p *pendingWrites) readable() error {
	if p.unavailable() == nil {
		return nil
	}
	p.admit.Lock()
	err := p.prepareJournal(false)
	p.admit.Unlock()
	if err = errors.Join(err, p.unavailable()); err != nil {
		return fmt.Errorf("%w: %w", errWatchNotDurable, err)
	}
	return nil
}

// settle waits for writes to these items that have arrived but are still
// being saved. They are older than the caller's own write, so it must find
// them in the queue. A journal that cannot be read may hold more of them, so
// the caller's write is refused too: it would make them look stale.
func (p *pendingWrites) settle(ctx context.Context, user int64, keys []core.RatingKey) error {
	if err := p.readable(); err != nil {
		return err
	}
	var wait []*admission
	p.mu.Lock()
	for _, a := range p.arriving {
		if a.key.user == user && slices.Contains(keys, a.key.key) {
			wait = append(wait, a)
		}
	}
	p.mu.Unlock()
	for _, a := range wait {
		select {
		case <-a.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// latest is the time of the newest queued or arriving write to an item.
func (p *pendingWrites) latest(k progressKey) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.latestLocked(k)
}

func (p *pendingWrites) latestLocked(k progressKey) time.Time {
	at := p.entries[k].progress.at
	for _, a := range p.arriving {
		if a.key == k && a.write.progress.at.After(at) {
			at = a.write.progress.at
		}
	}
	return at
}

// FenceViewerWrites closes admission for both viewers and waits for the queue
// worker to persist their accepted writes and for the journal to forget them:
// a later viewer can be given a removed one's ID. An aborted change reopens
// admission.
func (s *State) FenceViewerWrites(ctx context.Context, from, into int64) (func(bool), error) {
	if s.pending == nil {
		return func(bool) {}, nil
	}
	p := s.pending
	// Writes being saved now are about to be accepted. Let them land so
	// that the fence counts them.
	p.admit.Lock()
	// An unreadable journal may hold writes of these viewers.
	if err := errors.Join(p.prepareJournal(true), p.unavailable()); err != nil {
		p.admit.Unlock()
		return nil, fmt.Errorf("%w: %w", core.ErrNotAvailable, err)
	}
	p.mu.Lock()
	if p.fences[from] != nil || into != 0 && p.fences[into] != nil {
		p.mu.Unlock()
		p.admit.Unlock()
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
	p.admit.Unlock()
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
		err := fence.err
		if err == nil {
			err = p.retireApplied()
		}
		if err == nil {
			return release, nil
		}
		release(false)
		return nil, err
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
		if w, ok := p.entries[progressKey{user, key}]; ok {
			out[key] = w
		}
	}
	return out
}
func (p *pendingWrites) userKeys(user int64) []core.RatingKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	var keys []core.RatingKey
	for k := range p.entries {
		if k.user == user {
			keys = append(keys, k.key)
		}
	}
	return keys
}

// userQueue lists a viewer's items with queued or arriving writes.
func (p *pendingWrites) userQueue(user int64) []core.RatingKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	keys := make(map[core.RatingKey]struct{})
	for k := range p.entries {
		if k.user == user {
			keys[k.key] = struct{}{}
		}
	}
	for _, a := range p.arriving {
		if a.key.user == user {
			keys[a.key.key] = struct{}{}
		}
	}
	return slices.Collect(maps.Keys(keys))
}

// next is the oldest entry that is due.
func (p *pendingWrites) next() (progressKey, pendingWrite, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var key progressKey
	var w pendingWrite
	found := false
	if p.waiting {
		return key, w, false
	}
	now := time.Now()
	for k, v := range p.entries {
		if (!found || v.seq < w.seq) && !p.retry[k].at.After(now) {
			key, w, found = k, v, true
		}
	}
	return key, w, found
}

// reopenWait is how long until the journal should be opened again, 0 when
// it is open.
func (p *pendingWrites) reopenWait() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.journalErr == nil {
		return 0
	}
	return max(time.Until(p.journalNext), time.Millisecond)
}

// retryWait is how long until a failed entry is due again, 0 for none.
func (p *pendingWrites) retryWait() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var wait time.Duration
	if p.waiting {
		return wait
	}
	for _, retry := range p.retry {
		if left := max(time.Until(retry.at), time.Millisecond); wait == 0 || left < wait {
			wait = left
		}
	}
	return wait
}
func (p *pendingWrites) apply(ctx context.Context, k progressKey, w pendingWrite) error {
	err := p.s.applyWatchChain(ctx, k, w.progress, true)
	// database/sql can roll back on its own when the attempt expires. If
	// that rollback wins the race with Commit, Commit returns ErrTxDone.
	if errors.Is(err, sql.ErrTxDone) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ctx.Err()
	}
	return err
}

// settleLocked hands the journal rows of finished actions to retireApplied.
func (p *pendingWrites) settleLocked(w progressWrite) {
	for action := &w; action != nil; action = action.before {
		if applied, ok := p.held[action.seq]; ok && !applied {
			p.held[action.seq] = true
			p.applied = append(p.applied, action.seq)
		}
	}
}

// A producer can extend the chain while its former head is flushing.
// Keep only the newer actions in the queue, leaving read snapshots intact.
func (p *pendingWrites) acknowledge(k progressKey, applied pendingWrite) {
	defer p.notify()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.settleLocked(applied.progress)
	delete(p.retry, k)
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
	w.progress.before = retainActions(w.progress.before, func(action *progressWrite) bool { return action.at.After(applied.progress.at) })
	p.entries[k] = w
}

// retireApplied removes finished actions from the journal.
func (p *pendingWrites) retireApplied() error {
	p.mu.Lock()
	unsure := p.unsure
	p.mu.Unlock()
	if unsure {
		p.admit.Lock()
		defer p.admit.Unlock()
		return p.rewriteJournal()
	}
	p.retiring.Lock()
	defer p.retiring.Unlock()
	p.mu.Lock()
	seqs, journal := slices.Clone(p.applied), p.journal
	p.mu.Unlock()
	if len(seqs) == 0 {
		return nil
	}
	if journal == nil {
		return errWatchNotDurable
	}
	if err := journal.retire(seqs); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.applied = slices.Delete(p.applied, 0, len(seqs))
	for _, seq := range seqs {
		delete(p.held, seq)
	}
	p.updateFloorLocked()
	return nil
}

// unretired counts what retireApplied has to do. After a failed save that
// includes removing the refused writes, which a restart would replay.
func (p *pendingWrites) unretired() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unsure {
		return len(p.applied) + 1
	}
	return len(p.applied)
}

// finalWatchError reports a write that can never apply: its viewer is gone.
// Anything else may be the database's trouble rather than the write's, and
// an accepted write is not dropped for that.
func finalWatchError(err error) bool { return errors.Is(err, core.ErrUnauthorized) }

func (p *pendingWrites) run() {
	defer close(p.done)
	var retireAfter time.Time
	retire := func() {
		if err := p.retireApplied(); err != nil {
			retireAfter = time.Now().Add(retireRetryDelay)
			p.s.log.Warn("state: could not clear applied watch changes from the journal", "err", err)
		}
	}
	for {
		if p.unretired() >= retireBatch && !time.Now().Before(retireAfter) {
			retire()
		}
		k, w, ok := p.next()
		if !ok {
			wait := p.retryWait()
			lingering := p.unretired() != 0
			if lingering {
				linger := max(retireLinger, time.Until(retireAfter))
				if wait == 0 || linger < wait {
					wait = linger
				} else {
					lingering = false
				}
			}
			reopen := p.reopenWait()
			if reopen != 0 && (wait == 0 || reopen < wait) {
				wait, lingering = reopen, false
			}
			var due <-chan time.Time
			var timer *time.Timer
			if wait > 0 {
				timer = time.NewTimer(wait)
				due = timer.C
			}
			select {
			case <-p.stop:
			case <-p.wake:
				lingering = false
			case <-due:
			}
			if timer != nil {
				timer.Stop()
			}
			select {
			case <-p.stop:
				return
			default:
			}
			if lingering {
				retire()
			}
			if reopen != 0 {
				// Accepted writes may be waiting in it, with no request to
				// ask for them.
				p.admit.Lock()
				_ = p.prepareJournal(false)
				p.admit.Unlock()
			}
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		err := p.apply(ctx, k, w)
		cancel()
		if err == nil {
			p.acknowledge(k, w)
			continue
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
			final := finalWatchError(err)
			if fence != nil {
				if fence.err == nil {
					fence.err = err
					close(fence.done)
				}
			} else if final && current.seq == w.seq {
				p.settleLocked(w.progress)
				delete(p.entries, k)
				delete(p.retry, k)
				p.work.Done()
			}
			var retry applyRetry
			if fence == nil && !final {
				retry = p.retry[k]
				retry.at = time.Now().Add(min(applyRetryMin<<min(retry.failures, 10), applyRetryMax))
				retry.failures++
				p.retry[k] = retry
			}
			p.mu.Unlock()
			if fence == nil {
				if final {
					p.s.log.Warn("state: dropping watch write that cannot be applied", "user", k.user, "key", k.key, "kind", w.kind, "err", err)
				} else {
					p.s.log.Warn("state: watch write failed and will be retried", "user", k.user, "key", k.key, "kind", w.kind, "failures", retry.failures, "err", err)
				}
				continue
			}
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-p.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// close seals admission and applies what is queued. Entries that remain
// when it fails stay in the journal for the next start.
func (p *pendingWrites) close(ctx context.Context) error {
	p.admit.Lock() // a save in progress is an accepted write to drain
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.stop)
	}
	held := p.waiting && p.journal != nil
	p.mu.Unlock()
	p.admit.Unlock()
	// App shutdown can seal and drain before State.Close runs. If the
	// worker already stopped, an expired deadline still permits an empty
	// queue to close successfully.
	select {
	case <-p.done:
	default:
		select {
		case <-p.done:
		case <-ctx.Done():
			p.s.log.Warn("state: pending watch writes could not be flushed", "err", ctx.Err())
			return ctx.Err()
		}
	}
	if held {
		return nil // this start never got as far as applying them
	}
	var failed error
	for _, k := range p.queued() {
		for {
			p.mu.Lock()
			w, ok := p.entries[k]
			p.mu.Unlock()
			if !ok {
				break
			}
			err := p.apply(ctx, k, w)
			if store.IsWriteContention(err) {
				p.s.log.Warn("state: pending watch writes could not be flushed", "err", err)
				return err
			}
			if err != nil && !finalWatchError(err) {
				p.s.log.Warn("state: pending watch write could not be applied", "user", k.user, "key", k.key, "kind", w.kind, "err", err)
				if failed == nil {
					failed = err
				}
				break
			}
			if err != nil {
				p.s.log.Warn("state: dropping watch write that cannot be applied", "user", k.user, "key", k.key, "kind", w.kind, "err", err)
			}
			p.acknowledge(k, w)
		}
	}
	return failed
}

// queued lists the entries, oldest first.
func (p *pendingWrites) queued() []progressKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	keys := slices.Collect(maps.Keys(p.entries))
	slices.SortFunc(keys, func(a, b progressKey) int { return cmp.Compare(p.entries[a].seq, p.entries[b].seq) })
	return keys
}

// closeJournal releases the journal after the last close. Rows it cannot
// retire are recognised by their receipts at the next start.
func (p *pendingWrites) closeJournal() {
	if err := p.retireApplied(); err != nil {
		p.s.log.Warn("state: could not clear applied watch changes from the journal", "err", err)
	}
	p.admit.Lock() // a save still running must finish first
	defer p.admit.Unlock()
	p.retiring.Lock()
	defer p.retiring.Unlock()
	p.mu.Lock()
	journal := p.journal
	p.journal = nil
	p.mu.Unlock()
	if journal != nil {
		_ = journal.db.Close()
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
