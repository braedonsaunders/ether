package newznab

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type consoleFallbackKey struct{}

type consoleFallbacks struct {
	stop   context.Context
	cancel context.CancelFunc
	accept func([]core.Release) bool
}

// UntilConsoleMatch lets a console search cancel alternate queries once a
// completed source answer contains a release the resolver can use. Every
// source still gets its initial query, including those waiting for a slot.
func UntilConsoleMatch(ctx context.Context, accept func([]core.Release) bool) (context.Context, context.CancelFunc, func() bool) {
	stop, cancel := context.WithCancel(ctx)
	return context.WithValue(ctx, consoleFallbackKey{}, consoleFallbacks{stop: stop, cancel: cancel, accept: accept}), cancel, func() bool { return stop.Err() != nil }
}

func (f consoleFallbacks) answered(rs []core.Release) {
	if f.stop.Err() == nil && len(rs) > 0 && f.accept(rs) {
		f.cancel()
	}
}

func (f consoleFallbacks) context(ctx context.Context) (context.Context, func()) {
	alt, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(f.stop, cancel)
	if f.stop.Err() != nil {
		cancel()
	}
	return alt, func() {
		stop()
		cancel()
	}
}
