package runner

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// Shows is what the leader needs to look at the kept shows.
type Shows struct {
	// Episodes reads what the catalogue has stored of a show, and asks nobody.
	Episodes keep.ShowEpisodes
	// Known reports whether every live server knows kept shows
	// (keep.ShowStep). While one does not, no show is looked at: it lists
	// their episodes one by one and ends a show without them. What is due
	// stays due.
	Known func(context.Context) (bool, error)
}

const (
	// showsATurn and showPages bound what a turn does for shows, which come
	// after its jobs: the next turn runs what fell due meanwhile first.
	showsATurn = 20
	showPages  = 20
	// showsBlockedCheck is how soon the leader asks again whether the older
	// server is gone. One that leaves says so; one that crashed does not.
	showsBlockedCheck = 5 * time.Minute
	// lostShowsEvery is how often a turn that runs anyway looks for shows
	// that are gone without their episodes.
	lostShowsEvery = 24 * time.Hour
)

// showState is what a term knows of the shows from turn to turn.
type showState struct {
	// members: a server joined or left since the last turn. Set from the bus.
	members atomic.Bool
	blocked atomic.Bool // by an older server; read from the bus
	again   time.Time   // while blocked, when to ask again
	lostAt  time.Time   // when to look for lost shows next; zero is now
	more    bool        // a turn's bound was reached
}

// memberChanged notes that a server joined or left, and reports whether the
// leader waits for that.
func (s *showState) memberChanged() bool {
	s.members.Store(true)
	return s.blocked.Load()
}

// showsTurn looks at the shows that are due, after the turn's jobs, and first
// at those that are gone and left episodes behind. now is the turn's database
// time. It returns how much it did. A show that cannot be written leaves the
// others their turn; its error is returned with theirs. One whose episodes
// could not be read has been put off (ReconcileShow), and is only reported.
func (w worker) showsTurn(ctx context.Context, now time.Time) (progress int, err error) {
	if w.shows == nil {
		return 0, nil
	}
	st := w.showState
	st.more = false
	if st.members.Swap(false) {
		st.lostAt, st.again = time.Time{}, time.Time{}
	}
	if now.Before(st.again) {
		return 0, nil
	}
	w.seams.note("shows")
	var lost []int64
	looked := !now.Before(st.lostAt)
	if looked {
		if lost, err = w.store.LostShows(ctx); err != nil {
			return 0, err
		}
	}
	var due []int64
	if at, err := w.store.NextShowLook(ctx); err != nil {
		return 0, err
	} else if !at.IsZero() && !at.After(now) {
		if due, err = w.store.DueShows(ctx, showsATurn); err != nil {
			return 0, err
		}
	}
	if len(lost)+len(due) > 0 && w.shows.Known != nil {
		known, err := w.shows.Known(ctx)
		if err != nil || !known {
			// Not knowing is no reason to go on, nor to fail the turn.
			report(ctx, err)
			if !st.blocked.Swap(true) && err == nil {
				slog.Info("keep: kept shows wait until every server is up to date")
			}
			st.again = now.Add(showsBlockedCheck)
			return 0, nil
		}
		if st.blocked.Swap(false) && !looked {
			// It can have ended shows while it was here.
			if lost, err = w.store.LostShows(ctx); err != nil {
				return 0, err
			}
			looked = true
		}
	} else {
		st.blocked.Store(false)
	}
	st.again = time.Time{}
	if looked {
		st.lostAt = now.Add(lostShowsEvery)
	}
	var woken <-chan struct{}
	if w.wake != nil {
		woken = w.wake.next()
	}
	pages := showPages
	var errs error
	for i, id := range append(lost, due...) {
		w.seams.note("show")
		used, done, err := w.store.ReconcileShow(ctx, id, w.shows.Episodes, pages)
		pages, progress = pages-used, progress+used
		switch {
		case errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil:
			return progress, errors.Join(err, ctx.Err())
		case err != nil && done:
			report(ctx, err)
		case errors.Is(err, keep.ErrStale): // changed in between: it is due
		case err != nil:
			errs = errors.Join(errs, err)
		}
		if done {
			progress++
		}
		if i < len(lost) && !done {
			st.lostAt = time.Time{}
		}
		// What a person did meanwhile comes first.
		stop := pages <= 0 || i+1 == len(lost)+showsATurn
		select {
		case <-woken:
			stop = true
		default:
		}
		if stop {
			if i+1 < len(lost) {
				st.lostAt = time.Time{}
			}
			break
		}
	}
	st.more = errs == nil && st.lostAt.IsZero()
	return progress, errs
}

// nextShow is when the shows want the next turn; zero for never. A turn that
// could not finish wants it now.
func (w worker) nextShow(ctx context.Context, now time.Time) (time.Time, error) {
	switch st := w.showState; {
	case w.shows == nil:
		return time.Time{}, nil
	case st.more:
		return now, nil
	case now.Before(st.again):
		return st.again, nil
	}
	w.seams.note("next-show")
	return w.store.NextShowLook(ctx)
}
