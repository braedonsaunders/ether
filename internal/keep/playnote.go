package keep

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept copy that Play could not open leaves a note on the binding
// revision it was about: the reason and when. It is information only:
// nothing Keep or Play decides reads it. It counts only while its revision
// is the binding's, so a rebind, an unbind or a hold move ends it with no
// writer of its own; a successful kept open of that revision clears it.
func init() {
	store.Register("keep", 23, `
ALTER TABLE keep_bindings ADD COLUMN open_failed TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN open_failed_revision BIGINT;
ALTER TABLE keep_bindings ADD COLUMN open_failed_at BIGINT;
`)
	// open_started is when the open behind the last stored outcome began, in
	// microseconds of the database's clock (RecordOpen).
	store.Register("keep", 24, `ALTER TABLE keep_bindings ADD COLUMN open_started BIGINT;`)
}

// needOpenFailed is job_need for a hand-picked binding whose kept copy did
// not open (fillNeeds): the owner picked it, so nothing else replaces it.
const needOpenFailed JobOutcome = "open-failed"

// currentOpenFailed selects, on keep_bindings b, a note about the binding's
// own revision.
const currentOpenFailed = `b.open_failed<>'' AND b.open_failed_revision=b.revision`

// pickOpenFailed is 1 for a hand-picked binding with a current note (b).
const pickOpenFailed = `CASE WHEN b.bound_by='pick' AND ` + currentOpenFailed + ` THEN 1 ELSE 0 END`

// openFailedSQL reads the notes of the bindings a where clause selects,
// followed by ` AND ` + currentOpenFailed.
const openFailedSQL = `SELECT b.keep_id,b.title_key,b.open_failed,COALESCE(b.open_failed_at,0) FROM keep_bindings b`

// openFailedNote is a binding's current note.
type openFailedNote struct {
	reason string
	at     time.Time
}

// openFailedNotes reads the current notes of the bindings where (on
// keep_bindings b, with args) selects; none before keep/23.
func (s *Store) openFailedNotes(ctx context.Context, where string, args ...any) (map[[2]int64]openFailedNote, error) {
	out := map[[2]int64]openFailedNote{}
	if ok, err := s.applied(ctx, "keep", 23); err != nil || !ok {
		return out, err
	}
	err := s.each(ctx, openFailedSQL+where+` AND `+currentOpenFailed, func(rows *sql.Rows) error {
		var id, key, at int64
		var reason string
		err := rows.Scan(&id, &key, &reason, &at)
		out[[2]int64{id, key}] = openFailedNote{reason, fromMS(at)}
		return err
	}, args...)
	return out, err
}

// RecordOpen stores how one open of the kept copy of binding (keepID, title)
// at revision ended: reason is why it failed, empty when it opened. started
// is when that open began (PlayNotes.Open) and orders the outcomes: an open
// that began before the one stored last changes nothing, however late its
// outcome arrives. A stored start further ahead of the database's clock
// than playNoteMargin was written before that clock went back, and gives way
// to any outcome. A binding at another revision changes nothing. It reports
// whether the note changed (another reason, or none any more); only then is
// the binding's warning computed again and its keep named to the Ready
// record. It locks that binding row alone, and writes nothing before
// keep/24.
func (s *Store) RecordOpen(ctx context.Context, keepID int64, title core.RatingKey, revision, started int64, reason string) (changed bool, err error) {
	if ok, err := s.applied(ctx, "keep", 23, 24); err != nil || !ok {
		return false, err
	}
	warned := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		// Locked before anything is decided: an outcome another server is
		// writing is seen whole, or waits for this one.
		if _, err := st.lockChoice(ctx, keepID, title); errors.Is(err, ErrStale) {
			return nil // unbound
		} else if err != nil {
			return err
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		clock, clockArgs, err := st.clockSQL(ctx)
		if err != nil {
			return err
		}
		update := func(set string, setArgs []any, and string, andArgs ...any) (bool, error) {
			args := append(setArgs, started, keepID, title, revision, started)
			args = append(append(append(args, clockArgs...), playNoteMargin.Milliseconds()), andArgs...)
			res, err := tx.ExecContext(ctx, `UPDATE keep_bindings SET `+set+`open_started=? WHERE keep_id=? AND title_key=? AND revision=?
 AND (open_started IS NULL OR open_started<? OR open_started/1000>`+clock+`+?)`+and, args...)
			if err != nil {
				return false, err
			}
			n, err := res.RowsAffected()
			return n > 0, err
		}
		if reason != "" {
			changed, err = update(`open_failed=?,open_failed_revision=revision,open_failed_at=?,`, []any{reason, ms(now)},
				` AND (open_failed<>? OR open_failed_revision IS NULL OR open_failed_revision<>revision)`, reason)
		} else {
			changed, err = update(`open_failed='',open_failed_revision=NULL,open_failed_at=NULL,`, nil,
				` AND open_failed<>'' AND open_failed_revision=revision`)
		}
		if err != nil {
			return err
		}
		if !changed {
			// The note stays as it is; this outcome is still the newest.
			_, err = update(``, nil, ``)
			return err
		}
		// The leader tells the owner of a warning, and sleeps until it hears.
		if warned, err = st.needsMoved(ctx, oneBinding, keepID, title); err == nil && warned {
			err = s.notify(ctx, tx)
		}
		if err != nil {
			return err
		}
		return s.evidence(ctx, tx, EvidenceKeep(keepID))
	})
	if err == nil && warned {
		s.wake(ctx)
	}
	return changed && err == nil, err
}

const (
	// playNoteMargin is the most two servers' readings of the database's
	// clock can differ by: half a round trip each (noteReadMax), and the
	// drift of their own clocks (at most 500 millionths) while a reading is
	// used (noteReadingAge).
	playNoteMargin = 5 * time.Second
	noteReadMax    = 200 * time.Millisecond
	noteReadingAge = 2*mirrorBackstop + 10*time.Minute
	// noteReadingFresh is how old a reading must be for Clocked to take
	// another.
	noteReadingFresh = time.Minute
)

// noteClock tells the database's time from memory: one reading of it, and
// how long ago that was by this server's monotonic clock.
type noteClock struct {
	since func() time.Duration // the monotonic clock
	read  atomic.Pointer[noteReading]
	last  atomic.Int64 // the last start handed out
}

type noteReading struct {
	at time.Duration // on the monotonic clock
	db int64         // the database's time then, in microseconds
}

// renew reads the database's clock. A failed or slow reading leaves the
// earlier one in use until that is too old.
func (c *noteClock) renew(ctx context.Context, s *Store) {
	before := c.since()
	at, err := s.DatabaseTime(ctx)
	took := c.since() - before
	if err == nil && took <= noteReadMax {
		c.read.Store(&noteReading{at: before + took/2, db: at.UnixMicro()})
	}
}

// start is the database's time now, later than every start before it, in
// microseconds; false without a reading young enough. A start far behind the
// last one means the database's clock went back: starts follow it.
func (c *noteClock) start() (int64, bool) {
	r, now := c.read.Load(), c.since()
	if r == nil || now-r.at > noteReadingAge {
		return 0, false
	}
	at := r.db + (now - r.at).Microseconds()
	for {
		last := c.last.Load()
		next := at
		if last >= at && last-at <= playNoteMargin.Microseconds() {
			next = last + 1
		}
		if c.last.CompareAndSwap(last, next) {
			return next, true
		}
	}
}

// playNoteQueue bounds the outcomes Play has handed over and the worker has
// not taken yet, and those the worker still has to write; past it an outcome
// is dropped (the next kept play leaves its own).
const playNoteQueue = 32

// playNoteTimeout bounds one write.
const playNoteTimeout = 5 * time.Second

// playNoteRetries are the waits before an outcome that could not be written
// is tried again; after the last it is dropped.
var playNoteRetries = []time.Duration{2 * time.Second, 15 * time.Second, time.Minute}

type playNoteKey struct {
	keepID   int64
	title    core.RatingKey
	revision int64
}

type playNote struct {
	playNoteKey
	started int64
	reason  string // empty: the kept copy opened
	tries   int
	due     time.Duration // when it is tried next, on the monotonic clock
}

// PlayNotes takes the outcomes of Play's kept opens and writes them in the
// background, one server's worth: Play never waits on it and never fails
// because of it. A nil PlayNotes takes nothing.
//
// The newest open of a binding revision decides its note, whichever server
// it ran on. Opens on one server are in their exact order. Opens on two
// servers are ordered by the database's clock as each server reads it:
// normally right to a fraction of a second, and never off by more than
// playNoteMargin.
type PlayNotes struct {
	Log   *slog.Logger
	clock noteClock
	ch    chan playNote
	wake  chan struct{}                        // an open found no reading of the database's clock
	wait  func(time.Duration) <-chan time.Time // time.After, but for tests

	queued, unordered, dropped, written, cleared, failed atomic.Uint64
}

// NewPlayNotes returns an empty hand-off; Run writes what it takes.
func NewPlayNotes(log *slog.Logger) *PlayNotes {
	began := time.Now()
	return &PlayNotes{Log: log, clock: noteClock{since: func() time.Duration { return time.Since(began) }},
		ch: make(chan playNote, playNoteQueue), wake: make(chan struct{}, 1), wait: time.After}
}

// Clocked renews the reading of the database's clock, unless it is fresh.
// The Ready record calls it after its own reads, so Play finds one in
// memory.
func (n *PlayNotes) Clocked(ctx context.Context, s *Store) {
	if n == nil {
		return
	}
	if r := n.clock.read.Load(); r == nil || n.clock.since()-r.at >= noteReadingFresh {
		n.clock.renew(ctx, s)
	}
}

// Open says that Play opens h's kept copy now, before it asks for anything.
// The returned function hands over, without waiting, how that open ended:
// the reason it failed, or empty when the copy opened. An open whose outcome
// says nothing about the copy hands over nothing. Without a reading of the
// database's clock the outcome has no order and is dropped, and Run takes a
// reading for the next one. It is dropped too when the hand-off is full.
func (n *PlayNotes) Open(h Held) (ended func(reason string)) {
	if n == nil {
		return func(string) {}
	}
	started, ok := n.clock.start()
	if !ok {
		select {
		case n.wake <- struct{}{}:
		default: // it is already asked for
		}
	}
	return func(reason string) {
		if !ok {
			n.unordered.Add(1)
			return
		}
		select {
		case n.ch <- playNote{playNoteKey: playNoteKey{h.KeepID, h.TitleKey, h.BindingRevision}, started: started, reason: reason}:
			n.queued.Add(1)
		default:
			n.dropped.Add(1)
		}
	}
}

// Run writes the outcomes handed over until ctx ends. Of several for one
// binding revision only the one whose open began last is written. One that
// cannot be written is tried again (playNoteRetries), each at its own time,
// whatever is handed over meanwhile, unless a newer one takes its place. What
// is still waiting when ctx ends is not written: the next kept play leaves
// its own.
func (n *PlayNotes) Run(ctx context.Context, s *Store) {
	if n == nil || s == nil {
		return
	}
	pending := map[playNoteKey]playNote{}
	take := func(p playNote) {
		old, ok := pending[p.playNoteKey]
		switch {
		case !ok && len(pending) >= playNoteQueue:
			n.dropped.Add(1)
		case !ok || old.started < p.started:
			pending[p.playNoteKey] = p
		}
	}
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry:
		case <-n.wake:
		case p := <-n.ch:
			take(p)
		}
	drain:
		for range playNoteQueue - 1 {
			select {
			case p := <-n.ch:
				take(p)
			default:
				break drain
			}
		}
		n.clock.renew(ctx, s)
		for k, p := range pending {
			if p.due > n.clock.since() {
				continue
			}
			err := n.write(ctx, s, p)
			if ctx.Err() != nil {
				return
			}
			if err == nil || p.tries == len(playNoteRetries) {
				delete(pending, k)
				continue
			}
			p.due = n.clock.since() + playNoteRetries[p.tries]
			p.tries++
			pending[k] = p
		}
		retry = nil
		if len(pending) > 0 {
			next := time.Duration(math.MaxInt64)
			for _, p := range pending {
				next = min(next, p.due)
			}
			retry = n.wait(max(0, next-n.clock.since()))
		}
	}
}

func (n *PlayNotes) write(ctx context.Context, s *Store, p playNote) error {
	ctx, cancel := context.WithTimeout(ctx, playNoteTimeout)
	defer cancel()
	changed, err := s.RecordOpen(ctx, p.keepID, p.title, p.revision, p.started, p.reason)
	switch {
	case err != nil:
		n.failed.Add(1)
		if n.Log != nil {
			n.Log.Warn("keep: kept-open note not written", "keep", p.keepID, "title", p.title, "tries", p.tries+1, "err", err)
		}
	case changed && p.reason != "":
		n.written.Add(1)
	case changed:
		n.cleared.Add(1)
	}
	return err
}

// Status reports the notes on this node since start.
func (n *PlayNotes) Status() map[string]uint64 {
	if n == nil {
		return nil
	}
	return map[string]uint64{"queued": n.queued.Load(), "unordered": n.unordered.Load(), "dropped": n.dropped.Load(),
		"written": n.written.Load(), "cleared": n.cleared.Load(), "failed": n.failed.Load()}
}
