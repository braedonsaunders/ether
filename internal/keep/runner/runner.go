// Package runner drives read-only Keep matching under cluster leadership.
package runner

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/keep"
)

type Publication func(context.Context, *keep.Store, keep.Job) error

// Step must honor cancellation. Return local writes in Result.Publish so
// the runner can commit them with the decision using the latest lease.
type Step interface {
	Run(context.Context, keep.Job) Result
}

type Runner struct {
	Store   *keep.Store
	Cluster cluster.Cluster
	// NewPass creates a step with shared inventory and search results.
	// Long passes refresh it independently of SQL page boundaries.
	NewPass func() Step
}

const (
	pollEvery = 5 * time.Second
	// Refresh before starting a job once a download recheck interval has elapsed.
	readLifetime = 5 * time.Minute
)

func (r Runner) Run(ctx context.Context) {
	r.Cluster.RunAsLeader(ctx, "keep", func(ctx context.Context) {
		w := worker{store: r.Store, node: r.Cluster.Self().ID}
		if r.Cluster.Mode() == cluster.ModePostgres {
			w.epoch = r.Cluster.Epoch()
			if w.epoch == 0 {
				return
			}
		}
		ticker := time.NewTicker(pollEvery)
		defer ticker.Stop()
		started := false
		for ctx.Err() == nil {
			if !started {
				// RunAsLeader has joined the last term, including its step.
				if _, err := w.store.Requeue(ctx, w.node); err != nil {
					report(ctx, err)
				} else {
					started = true
				}
			}
			if started {
				report(ctx, w.pass(ctx, time.Now, r.NewPass))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func report(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil && !errors.Is(err, keep.ErrStale) {
		slog.Warn("keep runner", "error", err)
	}
}

type worker struct {
	store *keep.Store
	node  string
	epoch int64
}

func (w worker) pass(ctx context.Context, now func() time.Time, newPass func() Step) error {
	if _, err := w.store.RequeueExpired(ctx); err != nil {
		return err
	}
	var step Step
	var refresh time.Time
	return w.store.WalkDueJobs(ctx, 64, func(j keep.Job) error {
		leased, err := w.advance(ctx, j, claim, Result{})
		if err != nil {
			report(ctx, err)
			return nil
		}
		if leased.Status != keep.JobRunning {
			return nil
		}
		// This monotonic clock measures local cache age only. All job and
		// lease deadlines use database time.
		if at := now(); step == nil || !at.Before(refresh) {
			step = newPass()
			refresh = at.Add(readLifetime)
		}
		poll, heartbeat := time.NewTicker(pollEvery), time.NewTicker(renewEvery)
		defer poll.Stop()
		defer heartbeat.Stop()
		report(ctx, w.run(ctx, leased, step, poll.C, heartbeat.C))
		return ctx.Err()
	})
}

func (w worker) advance(ctx context.Context, j keep.Job, a action, r Result) (keep.Job, error) {
	return w.store.Advance(ctx, j, w.node, w.epoch, func(tx *keep.Store, current keep.Job, now time.Time, valid bool) (keep.Job, error) {
		next, ok := transition(current, event{action: a, node: w.node, now: now, current: valid, result: r, jitter: rand.Float64()})
		if !ok {
			return keep.Job{}, keep.ErrStale
		}
		if valid && a == finish && r.Publish != nil {
			if err := r.Publish(ctx, tx, current); err != nil {
				return keep.Job{}, err
			}
		}
		return next, nil
	})
}

// Only this goroutine writes job progress. Always drain the step before
// handing control back to the leadership loop.
func (w worker) run(ctx context.Context, j keep.Job, step Step, poll, heartbeat <-chan time.Time) error {
	child, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan Result, 1)
	input := j
	input.Attempts = slices.Clone(j.Attempts)
	go func() { done <- step.Run(child, input) }()
	var err error
	var stalePoll bool
	for err == nil {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-poll:
			err = w.store.CheckLease(ctx, j)
			stalePoll = errors.Is(err, keep.ErrStale)
		case <-heartbeat:
			j, err = w.advance(ctx, j, renew, Result{})
			if err == nil && j.Status != keep.JobRunning {
				err = keep.ErrStale
			}
		case r := <-done:
			if r.Release != nil {
				defer r.Release()
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_, err = w.advance(ctx, j, finish, r)
			return err
		}
	}
	stop()
	if r := <-done; r.Release != nil {
		r.Release()
	}
	if stalePoll && ctx.Err() == nil {
		// Only a changed setting or binding can still have our live lease.
		// Advance fences deletion, supersession, expiry and a new leader.
		if _, closeErr := w.advance(ctx, j, cancel, Result{}); closeErr != nil && !errors.Is(closeErr, keep.ErrStale) {
			return closeErr
		}
	}
	return err
}
