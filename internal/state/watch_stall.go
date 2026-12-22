package state

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A disk can take far longer than a player waits, or stop answering. A
// report then gets an answer without the save's result, and the client may
// send it again. One play must still count once:
//
//   - A report that arrives while a save is overdue is refused before
//     anything is written, and so is one whose turn has not come in time.
//   - One that is being written gets "not confirmed". If that save lands
//     after all, a mark in it is taken back, so a retry is the only one.
//     A position is kept: repeating it changes nothing.
//   - A retry that arrives before the first try is answered shares its
//     result.
//   - The process can stop between the save and its answer. The next start
//     treats the marks of the last save as in doubt, and a matching retry is
//     answered from the mark that was recovered.
//
// Recognising a retry takes a client identity. Without one, and once a mark
// has been answered, the same request again is a new play.

const (
	// watchSaveLimit is how long a report waits for its save.
	watchSaveLimit = 2 * time.Second
	// watchArrivingMax bounds the requests waiting for a save, retries that
	// share one included, and the writes they brought.
	watchArrivingMax = 1024
	// watchDoubtWindow is how long after a start a retry is expected.
	watchDoubtWindow = 10 * time.Minute
	// watchCloseGrace is what closing the journal may take past a deadline.
	watchCloseGrace = 200 * time.Millisecond
)

// ErrWatchSaveStalled means the disk did not save a watch change in time.
// With errWatchUnconfirmed the change may still count, but a retry from the
// same client will not make it count twice.
var ErrWatchSaveStalled = errors.New("state: saving watch changes is taking too long")

// limit is watchSaveLimit, unless a test changed it.
func (p *pendingWrites) limit() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limitLocked()
}

func (p *pendingWrites) limitLocked() time.Duration {
	if p.saveLimit > 0 {
		return p.saveLimit
	}
	return watchSaveLimit
}

type watchDoubt struct {
	action   progressWrite
	until    time.Time
	answered bool

	// Retries share the reads of the item's stored state. begun and ended
	// count them, and ws and err are the last one's result.
	begun, ended int
	ws           core.WatchStatus
	err          error
}

// sameMark reports whether b repeats a: the same explicit change from the
// same client. Two clients, or one that does not identify itself, may both
// mean it.
func sameMark(a, b progressWrite) bool {
	return a.manual() && a.kind == b.kind && a.state == b.state && SameViewing(a.origin, b.origin)
}

// supersedes reports whether later changes what the mark a left behind, so
// that repeating a afterwards is a new choice and not a retry. A playback
// report the mark would have rejected changes nothing.
func (p *pendingWrites) supersedes(a, later progressWrite) bool {
	if later.manual() {
		return later.kind != a.kind || later.state != a.state
	}
	_, applies := mergePendingWatch(a, later, p.s.ResumeAfter())
	return applies
}

// doubtLocked finds the recovered mark a retry repeats, unless something
// that arrived since then changes the item.
func (p *pendingWrites) doubtLocked(k progressKey, w progressWrite) *watchDoubt {
	now := time.Now()
	for _, doubt := range p.doubts[k] {
		if !now.Before(doubt.until) || !sameMark(doubt.action, w) {
			continue
		}
		for _, a := range p.arriving {
			if a.key == k && !a.withdrawn && p.supersedes(doubt.action, a.write.progress) {
				return nil
			}
		}
		return doubt
	}
	return nil
}

// answeredMark answers a retry from the mark the last run saved for it.
func (p *pendingWrites) answeredMark(ctx context.Context, k progressKey, w progressWrite) (time.Time, bool, error) {
	p.mu.Lock()
	doubt := p.doubtLocked(k, w)
	p.mu.Unlock()
	if doubt == nil {
		return time.Time{}, false, nil
	}
	// Direct writes do not pass through the queue. If one has changed the
	// item, this is the viewer's newest choice.
	ws, err := p.storedForDoubt(ctx, k, doubt)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("%w: %w", errWatchNotDurable, err)
	}
	if IsWatched(ws) != (w.kind == watchScrobble || w.state == "explicit-offline-complete") || ws.ViewOffset != 0 {
		return time.Time{}, false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refusalLocked(k.user) != nil {
		return time.Time{}, false, nil
	}
	if doubt.answered {
		// Another retry was answered while this one, already here, read.
		return doubt.action.at, true, nil
	}
	if p.doubtLocked(k, w) != doubt {
		return time.Time{}, false, nil
	}
	doubt.answered = true
	p.doubts[k] = slices.DeleteFunc(p.doubts[k], func(d *watchDoubt) bool { return d == doubt })
	return doubt.action.at, true, nil
}

// storedForDoubt reads the item's state. One read serves everyone who asked
// before it began. Reads for all items take turns: a crash can leave as many
// doubts as requests fit in the bound, and a hung disk must not hold a
// goroutine and a connection for each. Once a read is late, nobody starts to
// wait on it.
func (p *pendingWrites) storedForDoubt(ctx context.Context, k progressKey, doubt *watchDoubt) (core.WatchStatus, error) {
	p.mu.Lock()
	// A read already running may have missed a change made since it began.
	need := doubt.begun + 1
	p.mu.Unlock()
	for {
		p.mu.Lock()
		if doubt.ended >= need {
			defer p.mu.Unlock()
			return doubt.ws, doubt.err
		}
		late := p.doubtRead != nil && time.Since(p.doubtRead.started) >= p.limitLocked()
		p.mu.Unlock()
		if late {
			return core.WatchStatus{}, ErrWatchSaveStalled
		}
		err := p.joinJob(ctx, &p.doubtRead, func() error {
			defer p.trackIO(false)()
			p.mu.Lock()
			doubt.begun++
			read := p.readStored
			p.mu.Unlock()
			if read == nil {
				read = p.s.Get
			}
			ctx, cancel := context.WithTimeout(context.Background(), p.limit())
			defer cancel()
			ws, err := read(ctx, k.user, k.key)
			p.mu.Lock()
			doubt.ended, doubt.ws, doubt.err = doubt.begun, ws, err
			p.mu.Unlock()
			return nil
		})
		if err != nil {
			return core.WatchStatus{}, fmt.Errorf("%w: %w", ErrWatchSaveStalled, err)
		}
	}
}

// addDoubtLocked and settleDoubtsLocked keep only the marks nothing newer
// has changed.
func (p *pendingWrites) addDoubtLocked(k progressKey, w progressWrite) {
	if p.doubts == nil {
		p.doubts = make(map[progressKey][]*watchDoubt)
	}
	p.doubts[k] = append(p.doubts[k], &watchDoubt{action: w, until: time.Now().Add(watchDoubtWindow)})
}

func (p *pendingWrites) settleDoubtsLocked(k progressKey, later progressWrite) {
	if doubts := slices.DeleteFunc(p.doubts[k], func(d *watchDoubt) bool { return p.supersedes(d.action, later) }); len(doubts) != 0 {
		p.doubts[k] = doubts
	} else {
		delete(p.doubts, k)
	}
}

// unansweredMarkLocked finds the same mark still waiting for its save. It
// looks from the newest back and stops at anything that changes the item
// after it: watched, unwatched, watched must end watched.
func (p *pendingWrites) unansweredMarkLocked(k progressKey, w progressWrite) *admission {
	for _, a := range slices.Backward(p.arriving) {
		if a.key != k || a.finished || a.withdrawn {
			continue
		}
		if sameMark(a.write.progress, w) {
			return a
		}
		if p.supersedes(w, a.write.progress) {
			return nil
		}
	}
	return nil
}

// trackIO records work that can hang on the disk. blocking work holds up
// new reports.
func (p *pendingWrites) trackIO(blocking bool) func() {
	op := &watchIO{started: time.Now(), blocking: blocking}
	p.mu.Lock()
	if p.io == nil {
		p.io = make(map[*watchIO]struct{})
	}
	p.io[op] = struct{}{}
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.io, op)
		p.mu.Unlock()
	}
}

type watchIO struct {
	started  time.Time
	blocking bool
}

func (p *pendingWrites) oldestIOLocked(blockingOnly bool) time.Time {
	var oldest time.Time
	for op := range p.io {
		if (op.blocking || !blockingOnly) && (oldest.IsZero() || op.started.Before(oldest)) {
			oldest = op.started
		}
	}
	return oldest
}

func (p *pendingWrites) overdueLocked() error {
	if started := p.oldestIOLocked(true); !started.IsZero() && time.Since(started) >= p.limitLocked() {
		return fmt.Errorf("%w: %w", errWatchNotDurable, ErrWatchSaveStalled)
	}
	return nil
}

func (p *pendingWrites) overdue() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.overdueLocked()
}

// await returns the result of a save, or gives up on it when ctx ends.
func (p *pendingWrites) await(ctx context.Context, a *admission) (bool, time.Time, error) {
	select {
	case <-a.done:
	case <-ctx.Done():
		p.mu.Lock()
		if !a.finished {
			a.waiters--
			err := fmt.Errorf("%w: %w", errWatchNotDurable, ErrWatchSaveStalled)
			if a.saving {
				err = fmt.Errorf("%w: %w", err, errWatchUnconfirmed)
				a.abandoned = a.waiters == 0
			} else {
				a.withdrawn = a.waiters == 0
			}
			report := time.Since(p.stallLogged) >= time.Minute
			if report {
				p.stallLogged = time.Now()
			}
			waiting := len(p.arriving)
			p.mu.Unlock()
			if report {
				p.s.log.Error("state: the disk is not saving watch changes in time; new ones are refused", "limit", p.limit(), "waiting", waiting)
			}
			return false, time.Time{}, err
		}
		p.mu.Unlock()
		<-a.done
	}
	return a.accepted, a.write.progress.at, a.err
}

// lead saves arrivals until there are none. It is its own goroutine so that
// a stuck disk holds one, not every request.
func (p *pendingWrites) lead() {
	for {
		p.admit.Lock()
		p.admitArrivals()
		p.admit.Unlock()
		p.mu.Lock()
		if len(p.arriving) == 0 {
			p.leading = false
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
	}
}

// lockAdmit takes admit unless ctx ends first.
func (p *pendingWrites) lockAdmit(ctx context.Context) error {
	for wait := time.Millisecond; !p.admit.TryLock(); wait = min(2*wait, 20*time.Millisecond) {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return nil
}

// lockPrepared takes admit with the journal open and settled. When ctx ends
// during that work, admit is released once the work returns.
func (p *pendingWrites) lockPrepared(ctx context.Context, now bool) error {
	if err := p.lockAdmit(ctx); err != nil {
		return err
	}
	done := make(chan error)
	go func() {
		err := errors.Join(p.prepareJournal(now), p.unavailable())
		select {
		case done <- err:
		case <-ctx.Done():
			p.admit.Unlock()
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			p.admit.Unlock()
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// diskJob is work that cannot be cancelled. Everyone who needs it waits on
// the one run, so a hung disk holds one goroutine however many ask.
type diskJob struct {
	started time.Time
	done    chan struct{}
	err     error
}

// joinJob waits for the running job in slot, starting fn when there is none
// and the caller still has time.
func (p *pendingWrites) joinJob(ctx context.Context, slot **diskJob, fn func() error) error {
	p.mu.Lock()
	// Checked under the lock: the wait for it counts too.
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	job := *slot
	if job == nil {
		job = &diskJob{started: time.Now(), done: make(chan struct{})}
		*slot = job
		go func() {
			err := fn()
			p.mu.Lock()
			job.err, *slot = err, nil
			p.mu.Unlock()
			close(job.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-job.done:
		return job.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retireWithin clears everything applied so far from the journal, or
// returns when ctx ends. A run that was already going may have started too
// early to include all of it.
func (p *pendingWrites) retireWithin(ctx context.Context) error {
	p.mu.Lock()
	wanted := slices.Clone(p.applied)
	p.mu.Unlock()
	for {
		p.mu.Lock()
		left := p.unsure || slices.ContainsFunc(wanted, func(seq uint64) bool { _, held := p.held[seq]; return held })
		p.mu.Unlock()
		if !left {
			return nil
		}
		if err := p.joinJob(ctx, &p.retireJob, p.retireApplied); err != nil {
			return err
		}
	}
}

// WatchJournalHealth is a snapshot of the journal that keeps accepted watch
// changes. Taking it never waits for the disk.
type WatchJournalHealth struct {
	// State is "ok", "stalled" while a disk operation is overdue, or
	// "unavailable" while the journal cannot be opened. New watch changes
	// are refused unless it is "ok" or only clearing old ones is overdue.
	State          string `json:"state"`
	StalledSeconds int64  `json:"stalledSeconds,omitempty"`
	Refusing       bool   `json:"refusing,omitempty"`
	Waiting        int    `json:"waiting,omitempty"`
	Queued         int    `json:"queued,omitempty"`
	Error          string `json:"error,omitempty"`
}

// WatchJournalHealth returns nil when this State keeps no journal.
func (s *State) WatchJournalHealth() *WatchJournalHealth {
	if s == nil || s.pending == nil {
		return nil
	}
	p := s.pending
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.file == "" && p.journalErr == nil {
		return nil
	}
	h := &WatchJournalHealth{State: "ok", Queued: len(p.entries)}
	for _, a := range p.arriving {
		if !a.withdrawn {
			h.Waiting++
		}
	}
	if p.journalErr != nil {
		h.State, h.Refusing, h.Error = "unavailable", true, p.journalErr.Error()
	}
	if started := p.oldestIOLocked(false); !started.IsZero() && time.Since(started) >= p.limitLocked() {
		h.State, h.StalledSeconds = "stalled", int64(time.Since(started)/time.Second)
		h.Refusing = h.Refusing || p.overdueLocked() != nil
	}
	return h
}
