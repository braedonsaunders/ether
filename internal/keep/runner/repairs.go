package runner

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// Repairs is what the leader needs to put lost copies back.
type Repairs struct {
	// Known reports whether every live server knows losses (keep.RepairStep). While
	// one does not, nothing is begun: it would run the job as a search, and could
	// bind another release where a person had picked one.
	Known func(context.Context) (bool, error)
}

const (
	// repairLooks and lossPages bound what a turn does for losses.
	repairLooks = 20
	lossPages   = 10
	// repairsBlockedCheck is how soon the leader asks again whether the older
	// server is gone.
	repairsBlockedCheck = 5 * time.Minute
)

// repairState is what a term knows of the losses from turn to turn.
type repairState struct {
	ground string    // what they rest on (keep.Store.RepairGround), of the last turn
	known  bool      // a turn has read it
	again  time.Time // while an older server is there, when to ask again
	after  int64     // how far the walk for losses without a row has come
	found  bool      // it has ended
}

// repairTurn looks at the losses that are due, a torrent at a time, until it has
// begun one repair: its job runs in the next turn, together with what people
// pressed for meanwhile. Only with nothing due it goes on with the walk for
// losses without a row, once a term and again when an account is there, takes
// adds or is believed that was not before. It returns how much it did.
func (w worker) repairTurn(ctx context.Context, now time.Time, woken <-chan struct{}) (progress int, err error) {
	if w.repairs == nil {
		return 0, nil
	}
	st := w.repairState
	w.seams.note("repair-ground")
	ground, err := w.store.RepairGround(ctx)
	if err != nil {
		return 0, err
	}
	if !st.known || st.ground != ground {
		if err := w.store.RepairGroundChanged(ctx); err != nil {
			return 0, err
		}
		st.known, st.ground, st.after, st.found = true, ground, 0, false
	}
	if now.Before(st.again) {
		return 0, nil
	}
	w.seams.note("losses")
	due, err := w.store.DueLosses(ctx, repairLooks)
	if err != nil || len(due) == 0 && st.found && st.again.IsZero() {
		return 0, err
	}
	if w.repairs.Known != nil {
		if known, err := w.repairs.Known(ctx); err != nil || !known {
			report(ctx, err)
			if st.again.IsZero() && err == nil {
				slog.Info("keep: lost copies wait until every server is up to date")
			}
			st.again = now.Add(repairsBlockedCheck)
			return 0, w.store.HoldLosses(ctx)
		}
	}
	if !st.again.IsZero() {
		if err := w.store.RepairGroundChanged(ctx); err != nil {
			return 0, err
		}
		st.again = time.Time{}
		if due, err = w.store.DueLosses(ctx, repairLooks); err != nil {
			return 0, err
		}
	}
	interrupted := func() bool {
		select {
		case <-woken:
			return true
		default:
			return false
		}
	}
	var errs error
	for _, lost := range due {
		if interrupted() {
			return progress, errs
		}
		w.seams.note("repair")
		begun, err := w.store.RepairTorrent(ctx, lost)
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			return progress, errors.Join(err, ctx.Err())
		}
		if err != nil { // the others have their turn all the same
			errs = errors.Join(errs, err)
			continue
		}
		progress++
		if begun {
			return progress, errs
		}
	}
	for page := 0; len(due) == 0 && !st.found && page < lossPages && !interrupted(); page++ {
		w.seams.note("find-losses")
		next, more, err := w.store.FindLosses(ctx, st.after)
		if err != nil {
			return progress, err
		}
		progress++
		st.after, st.found = next, !more
	}
	return progress, errs
}

// nextRepair is when the losses want the next turn; zero for never.
func (w worker) nextRepair(ctx context.Context, now time.Time) (time.Time, error) {
	st := w.repairState
	switch {
	case w.repairs == nil:
		return time.Time{}, nil
	case now.Before(st.again):
		return st.again, nil
	case !st.found:
		return now, nil
	}
	w.seams.note("next-loss")
	return w.store.NextLoss(ctx)
}
