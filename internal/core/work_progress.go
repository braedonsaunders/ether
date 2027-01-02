package core

import (
	"context"
	"time"
)

type workProgressKey struct{}

type workProgress struct {
	timer  *time.Timer
	limit  time.Duration
	stored func(n int)
}

// ErrNoProgress is the cause of a context that WithProgressLimit has ended.
var ErrNoProgress = noProgress{}

type noProgress struct{}

func (noProgress) Error() string { return "nothing was stored for too long" }
func (noProgress) Unwrap() error { return context.DeadlineExceeded }

// WithProgressLimit ends work that has stored nothing for limit. NoteProgress under
// ctx begins the time again and passes its number to stored, which may be nil.
func WithProgressLimit(parent context.Context, limit time.Duration, stored func(n int)) (context.Context, context.CancelFunc) {
	ctx, end := context.WithCancelCause(parent)
	timer := time.AfterFunc(limit, func() { end(ErrNoProgress) })
	return context.WithValue(ctx, workProgressKey{}, workProgress{timer, limit, stored}), func() {
		timer.Stop()
		end(context.Canceled)
	}
}

// NoteProgress says that the work under ctx has stored n more things.
func NoteProgress(ctx context.Context, n int) {
	if p, ok := ctx.Value(workProgressKey{}).(workProgress); ok && ctx.Err() == nil {
		p.timer.Reset(p.limit)
		if p.stored != nil {
			p.stored(n)
		}
	}
}

// PauseProgress stops the time of the work under ctx while it waits for its turn, and
// returns what begins it again.
func PauseProgress(ctx context.Context) (resume func()) {
	p, ok := ctx.Value(workProgressKey{}).(workProgress)
	if !ok || !p.timer.Stop() {
		return func() {}
	}
	return func() { p.timer.Reset(p.limit) }
}
