package runner

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// Alerts is what the leader needs to tell the owner of what needs them.
type Alerts struct {
	// Configured has the credential of each provider in use, by its ID.
	Configured func() map[string]string
	// Announce makes the message of a. queue writes it in the transaction that
	// marks a as told; sent follows its commit.
	Announce func(ctx context.Context, a keep.Alert) (queue func(context.Context, *sql.Tx) error, sent func(), err error)
}

const (
	// alertRetry is how soon what failed is tried again.
	alertRetry = 5 * time.Minute
	// alertTries is how often a turn compares again when what it was to tell
	// changed meanwhile.
	alertTries = 3
)

// alertState is what a term knows of the alerts from turn to turn.
type alertState struct {
	compared    bool
	wakes, told uint64    // the wakes and keep.Store.Told when it last compared
	again       time.Time // after a failure
}

// alertTurn tells the owner what is due, and returns when it has to run again;
// zero for never. What warns is compared when a term starts, after a wake,
// after a write here that can change it, and at a stored time. It comes last in
// a turn, and what fails in it is only reported and tried again: no other work
// waits for a message. An error is the turn's: a lost leadership, or no clock.
func (w worker) alertTurn(ctx context.Context) (time.Time, error) {
	if w.alerts == nil {
		return time.Time{}, nil
	}
	w.seams.note("alerts")
	st := w.alertState
	seen := alertState{compared: true, told: w.store.Told()}
	if w.wake != nil {
		_, seen.wakes = w.wake.take()
	}
	// Not the turn's time: its jobs can have taken long.
	now, err := w.store.DatabaseTime(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if now.Before(st.again) {
		return st.again, nil
	}
	next, err := w.store.NextAlert(ctx)
	if err == nil && (*st != seen || !next.IsZero() && !next.After(now)) {
		w.seams.note("compare-alerts")
		if err = w.tell(ctx, now); err == nil {
			*st = seen
			next, err = w.store.NextAlert(ctx)
		}
	}
	switch {
	case errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil:
		return time.Time{}, errors.Join(err, ctx.Err())
	case errors.Is(err, keep.ErrPending): // an upgrade is at work, and wakes nobody
		st.again = now.Add(needsRetry)
	case err != nil:
		report(ctx, err)
		st.again = now.Add(alertRetry)
	default:
		return next, nil
	}
	return st.again, nil
}

// tell tells of each thing by itself: one that fails leaves the others theirs.
func (w worker) tell(ctx context.Context, now time.Time) error {
	for range alertTries {
		alerts, err := w.store.DueAlerts(ctx, now, w.alerts.Configured())
		if err != nil {
			return err
		}
		var errs error
		stale := false
		for _, a := range alerts {
			queue, sent, err := w.alerts.Announce(ctx, a)
			if err == nil {
				err = w.store.TellAlert(ctx, a, queue)
			}
			switch {
			case errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil:
				return errors.Join(err, ctx.Err())
			case errors.Is(err, keep.ErrStale):
				stale = true
			case err != nil:
				errs = errors.Join(errs, err)
			default:
				sent()
			}
		}
		if errs != nil || !stale {
			return errs
		}
	}
	return keep.ErrStale
}
