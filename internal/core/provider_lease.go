package core

import (
	"context"
	"io"
	"sync/atomic"
)

type providerLeaseKey struct{}

type providerLease struct {
	cancel  context.CancelFunc
	mayRead atomic.Pointer[func() bool]
}

// WithProviderLeaseCancel lets a provider limiter stop the HTTP request if a
// distributed connection lease is lost. Callers still release on body close.
func WithProviderLeaseCancel(ctx context.Context, cancel context.CancelFunc) context.Context {
	return context.WithValue(ctx, providerLeaseKey{}, &providerLease{cancel: cancel})
}

func ProviderLeaseCancel(ctx context.Context) context.CancelFunc {
	if l, ok := ctx.Value(providerLeaseKey{}).(*providerLease); ok {
		return l.cancel
	}
	return nil
}

// GuardProviderReads is for the limiter: mayRead is asked before every read of
// the answer. A cancel alone comes too late for a process that was frozen and
// reads before its timers have run.
func GuardProviderReads(ctx context.Context, mayRead func() bool) {
	if l, ok := ctx.Value(providerLeaseKey{}).(*providerLease); ok {
		l.mayRead.Store(&mayRead)
	}
}

// ProviderBody is the answer to a request made under ctx, as its reader takes it.
func ProviderBody(ctx context.Context, body io.ReadCloser) io.ReadCloser {
	if l, ok := ctx.Value(providerLeaseKey{}).(*providerLease); ok {
		return guardedProviderRead{body, l}
	}
	return body
}

type guardedProviderRead struct {
	io.ReadCloser
	l *providerLease
}

func (r guardedProviderRead) Read(data []byte) (int, error) {
	if mayRead := r.l.mayRead.Load(); mayRead != nil && !(*mayRead)() {
		return 0, context.Canceled
	}
	return r.ReadCloser.Read(data)
}
