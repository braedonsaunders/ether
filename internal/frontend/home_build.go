package frontend

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type homeBuildKey struct{}

// WithHomeResponseBudget marks routes with a separate HTTP response budget.
func WithHomeResponseBudget(ctx context.Context, budget time.Duration) context.Context {
	return context.WithValue(ctx, homeBuildKey{}, time.Now().Add(budget))
}

func HasHomeResponseBudget(ctx context.Context) bool {
	_, enabled := ctx.Value(homeBuildKey{}).(time.Time)
	return enabled
}

// HomeResponseDeadline returns the earlier of the HTTP request and Home budgets.
func HomeResponseDeadline(ctx context.Context) (time.Time, bool) {
	deadline, ok := ctx.Deadline()
	if response, marked := ctx.Value(homeBuildKey{}).(time.Time); marked && (!ok || response.Before(deadline)) {
		deadline, ok = response, true
	}
	return deadline, ok
}

// HomeResponseCutoff leaves room for the protocol handler to write its partial.
func HomeResponseCutoff(ctx context.Context) (<-chan time.Time, func()) {
	deadline, ok := HomeResponseDeadline(ctx)
	if !ok {
		return nil, func() {}
	}
	timer := time.NewTimer(time.Until(deadline) - 100*time.Millisecond)
	return timer.C, func() { timer.Stop() }
}

var fullHomeWorkers = make(chan struct{}, 3)
var errHomeBuildCeiling = errors.New("home build safety limit reached")

type homeBuildStageKey struct{}

// StartHomeBuild shares a concurrency cap across protocols. The ceiling starts
// after admission, and the slot follows actual build exit.
func StartHomeBuild(ctx context.Context, warn func(string)) (context.Context, func(), bool) {
	select {
	case fullHomeWorkers <- struct{}{}:
	case <-ctx.Done():
		return ctx, func() {}, false
	}
	if ctx.Err() != nil {
		<-fullHomeWorkers
		return ctx, func() {}, false
	}
	ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Minute, errHomeBuildCeiling)
	stage := &atomic.Pointer[string]{}
	initial := "preparing home"
	stage.Store(&initial)
	stopWarning := context.AfterFunc(ctx, func() {
		if context.Cause(ctx) == errHomeBuildCeiling {
			warn(*stage.Load())
		}
	})
	return context.WithValue(ctx, homeBuildStageKey{}, stage), func() {
		if context.Cause(ctx) != errHomeBuildCeiling {
			stopWarning()
		}
		cancel()
		<-fullHomeWorkers
	}, true
}

func SetHomeBuildStage(ctx context.Context, row string) {
	if stage, ok := ctx.Value(homeBuildStageKey{}).(*atomic.Pointer[string]); ok {
		stage.Store(&row)
	}
}

func FullHomeBuild(ctx context.Context) bool {
	return ctx.Value(homeBuildStageKey{}) != nil
}

// WithFullHomeWorkPending observes unfinished inputs without selecting the
// foreground's ready-only personalization path.
func WithFullHomeWorkPending(ctx context.Context, pending func()) context.Context {
	return core.WithHomePageWorkPending(ctx, pending)
}
