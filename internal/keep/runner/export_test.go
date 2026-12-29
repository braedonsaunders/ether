package runner

import (
	"context"
	"testing"
	"time"
)

// RecordWarnings returns the warnings since the last call.
func RecordWarnings(t *testing.T) func() []string {
	return recordWarnings(t).take
}

// TurnOnce runs one leader turn of r as node (epoch zero, the first turn of
// a term), for tests outside the package.
func TurnOnce(ctx context.Context, r Runner, node string) error { return Term(r, node)(ctx) }

// Term returns the turns of one term.
func Term(r Runner, node string) func(context.Context) error {
	w := worker{store: r.Store.AsLeader(node, 0), node: node, rec: r.Reconcile, rs: &reconState{}, catalogue: r.Catalogue,
		repairs: r.Repairs, repairState: &repairState{}, addsOn: r.AddsOn}
	started := false
	return func(ctx context.Context) error {
		return w.turn(ctx, &started, func() Step { return r.NewPass(w.store) }).err
	}
}

// LoopChecks runs the loop that looks at kept NZBs until ctx ends. sleep has the time
// go by that it would wait.
func LoopChecks(ctx context.Context, r Runner, now func() time.Time, sleep func(time.Duration)) {
	r.seams = &seams{now: now, armChecks: func(wait time.Duration) (<-chan time.Time, func() bool) {
		sleep(wait)
		over := make(chan time.Time, 1)
		over <- now()
		return over, func() bool { return true }
	}}
	r.checkLoop(ctx, r.Store, newSignal())
}

// SleepsAfter runs r until it has nothing to do before a time, and says how long that
// is; zero is until it is woken.
func SleepsAfter(ctx context.Context, r Runner, now func() time.Time) (wait time.Duration) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	r.seams = &seams{now: now, arm: func(_ time.Time, left time.Duration) (<-chan time.Time, func() bool) {
		wait = left
		return nil, func() bool { return true }
	}, asleep: func(pending func() bool) {
		if !pending() {
			stop()
			return
		}
		wait = 0
	}}
	r.Run(ctx)
	return wait
}
