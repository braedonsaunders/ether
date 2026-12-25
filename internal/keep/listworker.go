package keep

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
)

// listWorker keeps keep_list equal to its sources where no write of Keep's
// does. The Ready record tells it what it read again; it reads that for
// itself, on its own goroutine and with its own backoff, so nothing that
// happens to the list holds up the record Play asks.
type listWorker struct {
	mu   sync.Mutex // guards what is left to read; never held during a read
	full bool
	ids  map[int64]bool
	kick chan struct{}
	// settled is closed once the server's start has settled; nil: nothing to
	// wait for. A full read asked for before that waits (late), unless rows
	// are still to be built, after an upgrade or a restore: the list
	// answers nobody until then. late belongs to whoever reads.
	settled <-chan struct{}
	late    bool
	// Tests replace these: the write of rows, and the backoff's timer.
	write func(context.Context, *Store, []int64) error
	timer func(time.Duration) <-chan time.Time
}

func newListWorker() *listWorker {
	return &listWorker{ids: map[int64]bool{}, kick: make(chan struct{}, 1), write: func(ctx context.Context, s *Store, ids []int64) error { return s.RefreshList(ctx, ids) }, timer: time.After}
}

// hear queues keeps to be read again, or with full every one. The named ones
// stay queued beside a full read, which may have to wait. It never blocks on
// a read.
func (l *listWorker) hear(full bool, ids ...int64) {
	l.mu.Lock()
	for _, id := range ids {
		l.ids[id] = true
	}
	if l.full = l.full || full; len(l.ids) > listInline {
		l.full = true
		clear(l.ids)
	}
	l.mu.Unlock()
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

const (
	listRetryMin = time.Second
	listRetryMax = time.Minute
)

// run works off what is heard until ctx ends. A read that failed is made
// again after a backoff.
func (l *listWorker) run(ctx context.Context, s *Store, log *slog.Logger) {
	settled := l.settled
	for failed := 0; ; {
		select {
		case <-ctx.Done():
			return
		case <-settled:
			if settled = nil; !l.late {
				continue
			}
			l.late = false
			l.hear(true)
			continue
		case <-l.kick:
		}
		err := l.read(ctx, s)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			failed = 0
			continue
		}
		if !errors.Is(err, ErrPending) && log != nil {
			log.Warn("keep: kept list index not refreshed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-l.timer(min(listRetryMin<<min(failed, 10), listRetryMax)):
		}
		failed++
		l.hear(false) // what was not read is still queued
	}
}

// read works off what is queued; what it could not is queued again. While
// the accounts are not known everything waits for the next call.
func (l *listWorker) read(ctx context.Context, s *Store) error {
	accounts, known := s.listAccounts()
	if !known {
		return nil
	}
	l.mu.Lock()
	full, ids := l.full, slices.Sorted(maps.Keys(l.ids))
	l.full, l.ids = false, map[int64]bool{}
	l.mu.Unlock()
	err := l.refresh(ctx, s, accounts, full, ids)
	if err != nil {
		l.hear(full, ids...)
		select { // the backoff comes first
		case <-l.kick:
		default:
		}
	}
	return err
}

// starting reports a server whose start has not settled.
func (l *listWorker) starting() bool {
	if l.settled == nil {
		return false
	}
	select {
	case <-l.settled:
		return false
	default:
		return true
	}
}

func (l *listWorker) refresh(ctx context.Context, s *Store, accounts ListAccounts, full bool, ids []int64) error {
	if ok, err := s.applied(ctx, "keep", 18, 25); err != nil || !ok {
		if err == nil {
			err = ErrPending
		}
		return err
	}
	asked, done, err := s.listReads(ctx)
	if err != nil {
		return err
	}
	if full && asked <= done && l.starting() {
		l.late, full = true, false
	}
	if full || asked > done {
		return l.readAll(ctx, s, accounts, asked)
	}
	if len(ids) == 0 {
		return nil
	}
	var stale []int64
	err = s.snapshot(ctx, func(st *Store) (err error) {
		if ids, err = st.firstRows(ctx, ids); err != nil {
			return err
		}
		var page Page
		if err = st.readKeeps(ctx, &page, ids, Evidence{Configured: accounts.Configured}); err == nil {
			stale, err = st.staleList(ctx, ids, page.Keeps, accounts)
		}
		return err
	})
	if err != nil || len(stale) == 0 {
		return err
	}
	return l.write(ctx, s, stale)
}

// readAll makes full reads until one was not overtaken: by another asked
// for since it began (asked is the last before), or by other accounts. It
// finishes those asked for before it began, no later one.
func (l *listWorker) readAll(ctx context.Context, s *Store, accounts ListAccounts, asked int64) error {
	for {
		if err := l.readOnce(ctx, s, accounts); err != nil {
			return err
		}
		began := asked
		now, known := s.listAccounts()
		if same := !known || now.equal(accounts); same {
			if _, err := s.db.ExecContext(ctx, `UPDATE keep_list_reads SET done=? WHERE id=1 AND done<?`, began, began); err != nil {
				return err
			}
		} else {
			accounts, began = now, -1
		}
		var err error
		if asked, _, err = s.listReads(ctx); err != nil || asked == began {
			return err
		}
	}
}

func (l *listWorker) readOnce(ctx context.Context, s *Store, accounts ListAccounts) error {
	for after, more := int64(0), true; more; {
		var stale []int64
		err := s.snapshot(ctx, func(st *Store) error {
			var page Page
			if err := st.readListed(ctx, &page, after, mirrorPage, Evidence{Configured: accounts.Configured}); err != nil {
				return err
			}
			if more = len(page.Keeps) == mirrorPage; more {
				after = page.Keeps[len(page.Keeps)-1].ID
			}
			var err error
			stale, err = st.staleList(ctx, nil, page.Keeps, accounts)
			return err
		})
		if err == nil && len(stale) > 0 {
			err = l.write(ctx, s, stale)
		}
		if err != nil {
			return err
		}
	}
	shows, err := s.keptShowIDs(ctx)
	if err != nil {
		return err
	}
	for part := range slices.Chunk(shows, mirrorPage) {
		var stale []int64
		if err := s.snapshot(ctx, func(st *Store) (err error) {
			var page Page
			if err = st.readKeeps(ctx, &page, part, Evidence{Configured: accounts.Configured}); err == nil {
				stale, err = st.staleList(ctx, part, page.Keeps, accounts)
			}
			return err
		}); err != nil {
			return err
		}
		if len(stale) > 0 {
			if err := l.write(ctx, s, stale); err != nil {
				return err
			}
		}
	}
	gone, err := s.listOrphans(ctx)
	if err == nil && len(gone) > 0 {
		err = l.write(ctx, s, gone)
	}
	return err
}

// listReads are the full reads of the list asked for and the last finished.
func (s *Store) listReads(ctx context.Context) (asked, done int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT asked,done FROM keep_list_reads WHERE id=1`).Scan(&asked, &done)
	return asked, done, err
}

// staleList returns, of the keeps read and of ids, those whose stored row is
// not what was read, or whose keep is gone, in the snapshot that read them.
func (s *Store) staleList(ctx context.Context, ids []int64, keeps []Entry, a ListAccounts) (stale []int64, err error) {
	want, err := s.listRows(ctx, keeps, a)
	if err != nil {
		return nil, err
	}
	ids = slices.Clone(ids)
	for _, k := range keeps {
		ids = append(ids, k.ID)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	stored, err := s.storedList(ctx, ids, "")
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		row, kept := want[id]
		if old, had := stored[id]; kept != had || row != old {
			stale = append(stale, id)
		}
	}
	return stale, nil
}

// keptShowIDs are the shows somebody keeps, once they can be.
func (s *Store) keptShowIDs(ctx context.Context) (ids []int64, err error) {
	if ok, err := s.applied(ctx, "keep", showPassStep, seasonTurnStep); err != nil || !ok {
		return nil, err
	}
	shows, err := s.keptShows(ctx)
	for _, show := range shows {
		ids = append(ids, show.id)
	}
	return ids, err
}

// listOrphans are the rows of keeps that are gone or not listed: a server of
// an older version ended them, or lists what only a show keeps.
func (s *Store) listOrphans(ctx context.Context) (ids []int64, err error) {
	err = s.each(ctx, `SELECT keep_id FROM keep_list l WHERE NOT EXISTS(SELECT 1 FROM keep_titles k WHERE k.id=l.keep_id AND `+listedSQL("k.id")+`)`, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	})
	return ids, err
}

// RefreshList writes the rows of keeps again. Each is computed in the
// transaction that writes it, whatever its caller read.
func (s *Store) RefreshList(ctx context.Context, ids []int64) error {
	ids = slices.Sorted(slices.Values(ids))
	for part := range slices.Chunk(slices.Compact(ids), listInline) {
		if err := s.tx(ctx, func(tx *sql.Tx) error {
			st := s.WithTx(tx)
			for _, id := range part {
				st.touchKeep(id)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
