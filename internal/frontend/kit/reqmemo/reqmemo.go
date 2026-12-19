// Package reqmemo memoizes point reads for the length of one read request.
//
// A list page builds each item with the same helpers, and several of them
// read the same row (a viewer's track rules, a server setting, a title's
// resume record) once per item, or several times per item. The app attaches
// a memo to every GET and HEAD request; a helper that reads through Do asks
// the database once per key per request. Without a memo (a background job,
// a write request) Do just loads.
package reqmemo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// ttl bounds how long a value serves a long-lived request (an event
// stream), which must not read stale rows for its whole life.
const ttl = 2 * time.Second

type entry struct {
	v  any
	at time.Time
}

type memoKey struct{}
type pageSnapshotKey struct{}

// WithPageSnapshot retains memoized values through a bounded page render,
// including deferred painters. Ordinary request memos still expire on streams.
func WithPageSnapshot(ctx context.Context) context.Context {
	if !Active(ctx) {
		ctx = With(ctx)
	}
	return context.WithValue(ctx, pageSnapshotKey{}, true)
}

// PageSnapshot reports whether ctx is rendering a bounded page.
func PageSnapshot(ctx context.Context) bool {
	on, _ := ctx.Value(pageSnapshotKey{}).(bool)
	return on
}

type memo struct {
	mu sync.Mutex
	m  map[string]entry
	// inflight holds the load running for a key, so concurrent callers of
	// one request (a list page fanning out over its items) wait for that
	// one load instead of each running it.
	inflight map[string]*call
}

// call is one load shared by every caller that asks for its key while it
// runs. done closes when the load ends; v and err are set before that.
type call struct {
	done chan struct{}
	v    any
	err  error
	// panicked marks a load that panicked: waiters load for themselves.
	panicked bool
	// forgotten marks a load a writer invalidated while it ran: its value
	// may predate the write, so it is not remembered.
	forgotten bool
}

// With attaches an empty memo to ctx.
func With(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, memoKey{}, &memo{m: map[string]entry{}, inflight: map[string]*call{}})
}

func fromContext(ctx context.Context) *memo {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(memoKey{}).(*memo)
	return m
}

// Active reports whether ctx carries a memo: a read request.
func Active(ctx context.Context) bool {
	m := fromContext(ctx)
	return m != nil
}

// Lookup returns a fresh value without loading a missing entry.
func Lookup[T any](ctx context.Context, key string) (T, bool) {
	var zero T
	m := fromContext(ctx)
	if m == nil {
		return zero, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.m[key]; ok && (PageSnapshot(ctx) || time.Since(e.at) < ttl) {
		return as[T](e.v), true
	}
	return zero, false
}

// Do returns the memoized value for key, or loads, remembers and returns it.
// Concurrent callers of one request share a load already running for key:
// they wait for it and get its result, so load must not call Do for key
// itself (it would wait for its own load). A failed load is not remembered.
// Callers must not change a returned value that other callers share (copy
// slices and maps before changing them).
func Do[T any](ctx context.Context, key string, load func() (T, error)) (T, error) {
	m := fromContext(ctx)
	if m == nil {
		return load()
	}
	snapshot := PageSnapshot(ctx)
	for {
		m.mu.Lock()
		if e, ok := m.m[key]; ok && (snapshot || time.Since(e.at) < ttl) {
			m.mu.Unlock()
			return as[T](e.v), nil
		}
		if c, ok := m.inflight[key]; ok {
			m.mu.Unlock()
			if v, err, ok := wait[T](ctx, c); ok {
				return v, err
			}
			// The shared load panicked, or ended with its own caller's
			// cancellation while this caller can still read: load again.
			continue
		}
		c := &call{done: make(chan struct{})}
		if m.inflight == nil {
			m.inflight = map[string]*call{}
		}
		m.inflight[key] = c
		m.mu.Unlock()
		return lead(m, key, c, load)
	}
}

// lead runs load for every caller waiting on c and remembers a success.
func lead[T any](m *memo, key string, c *call, load func() (T, error)) (v T, err error) {
	c.panicked = true
	defer func() {
		m.mu.Lock()
		if m.inflight[key] == c {
			delete(m.inflight, key)
		}
		if !c.panicked && err == nil && !c.forgotten && len(m.m) < 16384 {
			m.m[key] = entry{v: v, at: time.Now()}
		}
		c.v, c.err = v, err
		m.mu.Unlock()
		close(c.done)
	}()
	v, err = load()
	c.panicked = false
	return v, err
}

// wait returns the result of the shared load c. ok is false when the
// caller must load for itself: the load panicked, or failed only because
// the context it ran under ended while this caller's context is live.
func wait[T any](ctx context.Context, c *call) (v T, err error, ok bool) {
	select {
	case <-c.done:
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err(), true
	}
	if c.panicked {
		var zero T
		return zero, nil, false
	}
	if c.err != nil && (errors.Is(c.err, context.Canceled) || errors.Is(c.err, context.DeadlineExceeded)) && ctx.Err() == nil {
		var zero T
		return zero, nil, false
	}
	return as[T](c.v), c.err, true
}

// as asserts a stored value, letting a nil interface value through as the
// zero T.
func as[T any](v any) T {
	if v == nil {
		var zero T
		return zero
	}
	return v.(T)
}

// Snapshot shares an in-flight load and its result across concurrent painters
// of a bounded response. The load can use other keys in the same memo.
func Snapshot[T any](ctx context.Context, key string, load func() (T, error)) (T, error) {
	m := fromContext(ctx)
	if m == nil || !PageSnapshot(ctx) {
		return Do(ctx, key, load)
	}
	snapshotKey := key + ":snapshot"
	m.mu.Lock()
	var once func() (T, error)
	if cached, ok := m.m[snapshotKey]; ok {
		once = cached.v.(func() (T, error))
	} else {
		once = sync.OnceValues(load)
		if len(m.m) < 16384 {
			m.m[snapshotKey] = entry{v: once, at: time.Now()}
		}
	}
	m.mu.Unlock()
	return once()
}

// ForgetSnapshot drops the point read and the coalesced page read for key.
func ForgetSnapshot(ctx context.Context, key string) {
	Forget(ctx, key)
	Forget(ctx, key+":snapshot")
}

// Forget drops key, for a request that writes what it read.
func Forget(ctx context.Context, key string) {
	if m := fromContext(ctx); m != nil {
		m.mu.Lock()
		delete(m.m, key)
		if c, ok := m.inflight[key]; ok {
			c.forgotten = true
			delete(m.inflight, key)
		}
		m.mu.Unlock()
	}
}

// ForgetPrefix drops every key starting with prefix.
func ForgetPrefix(ctx context.Context, prefix string) {
	if m := fromContext(ctx); m != nil {
		m.mu.Lock()
		for k := range m.m {
			if strings.HasPrefix(k, prefix) {
				delete(m.m, k)
			}
		}
		for k, c := range m.inflight {
			if strings.HasPrefix(k, prefix) {
				c.forgotten = true
				delete(m.inflight, k)
			}
		}
		m.mu.Unlock()
	}
}
