package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

type localStartupKey struct{}
type localStartupObserverKey struct{}

type localStartup struct {
	mu      sync.Mutex
	active  int
	since   time.Time
	waited  time.Duration
	changed chan struct{}
}

// WithLocalStartupWait scopes disk waits to one playback preparation.
func WithLocalStartupWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, localStartupKey{}, &localStartup{changed: make(chan struct{})})
}

func WithLocalStartupWaitObserver(ctx context.Context, report func(time.Duration)) context.Context {
	return context.WithValue(ctx, localStartupObserverKey{}, report)
}

func LocalStartupWaitTime(ctx context.Context) (time.Duration, bool) {
	if wait, _ := ctx.Value(localStartupKey{}).(*localStartup); wait != nil {
		return wait.snapshot()
	}
	return 0, false
}

func LocalStartupIOAllowed(ctx context.Context) bool {
	return ctx.Value(localStartupKey{}) != nil && ctx.Err() == nil && !IsBackgroundFileProbe(ctx) &&
		!IsWarmExtras(ctx) && (ExplicitPlay(ctx) || IsPlaybackDelivery(ctx))
}

// beginLocalStartupIO excludes a pending local filesystem operation from
// playback startup budgets. Explicit cancellation and external deadlines still apply.
func beginLocalStartupIO(ctx context.Context) (func(), bool) {
	if !LocalStartupIOAllowed(ctx) {
		return func() {}, false
	}
	wait := ctx.Value(localStartupKey{}).(*localStartup)
	wait.mu.Lock()
	if ctx.Err() != nil {
		wait.mu.Unlock()
		return func() {}, false
	}
	if wait.active == 0 {
		wait.since = time.Now()
	}
	wait.active++
	close(wait.changed)
	wait.changed = make(chan struct{})
	wait.mu.Unlock()
	return func() {
		wait.mu.Lock()
		wait.active--
		var elapsed time.Duration
		if wait.active == 0 {
			elapsed = time.Since(wait.since)
			wait.waited += elapsed
		}
		close(wait.changed)
		wait.changed = make(chan struct{})
		wait.mu.Unlock()
		if report, _ := ctx.Value(localStartupObserverKey{}).(func(time.Duration)); elapsed > 0 && report != nil {
			report(elapsed)
		}
	}, true
}

type localStartupDeadline struct {
	context.Context
	wait     *localStartup
	parent   context.Context
	deadline time.Time
	initial  time.Duration
	busy     func() time.Time
}

// end is when the deadline passes, not counting disk waits after now.
func (d localStartupDeadline) end(waited time.Duration) time.Time {
	end := d.deadline.Add(waited - d.initial)
	if d.busy != nil {
		if busy := d.busy(); busy.After(end) {
			return busy
		}
	}
	return end
}

func (w *localStartup) snapshot() (time.Duration, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.elapsedLocked(), w.active > 0
}

func (w *localStartup) elapsedLocked() time.Duration {
	elapsed := w.waited
	if w.active > 0 {
		elapsed += time.Since(w.since)
	}
	return elapsed
}

func (d localStartupDeadline) Deadline() (time.Time, bool) {
	waited, _ := d.wait.snapshot()
	end := d.end(waited)
	if parent, ok := d.parent.Deadline(); ok && parent.Before(end) {
		end = parent
	}
	return end, true
}

// WithLocalStartupTimeout is a startup deadline that counts time outside
// local disk I/O. Use ordinary deadlines for provider-specific operations.
func WithLocalStartupTimeout(parent context.Context, budget time.Duration, cause error) (context.Context, context.CancelFunc) {
	return WithLocalStartupTimeoutUnless(parent, budget, cause, nil)
}

// WithLocalStartupTimeoutUnless is WithLocalStartupTimeout that never passes
// before the time busy returns, for work that still gets somewhere.
func WithLocalStartupTimeoutUnless(parent context.Context, budget time.Duration, cause error, busy func() time.Time) (context.Context, context.CancelFunc) {
	if cause == nil {
		cause = context.DeadlineExceeded
	}
	wait, _ := parent.Value(localStartupKey{}).(*localStartup)
	if wait == nil {
		return context.WithTimeoutCause(parent, budget, cause)
	}
	ctx, cancel := newLimitContext(parent)
	initial, _ := wait.snapshot()
	deadline := localStartupDeadline{Context: ctx, parent: parent, wait: wait, deadline: time.Now().Add(budget), initial: initial, busy: busy}
	go func() {
		timer := time.NewTimer(budget)
		timer.Stop()
		defer timer.Stop()
		for {
			wait.mu.Lock()
			changed := wait.changed
			var expiry <-chan time.Time
			if wait.active == 0 {
				remaining := time.Until(deadline.end(wait.waited))
				if remaining <= 0 {
					cancel(limitReached{cause})
					wait.mu.Unlock()
					return
				}
				timer.Reset(remaining)
				expiry = timer.C
			}
			wait.mu.Unlock()
			select {
			case <-expiry:
			case <-changed:
				timer.Stop()
			case <-ctx.Done():
				return
			}
		}
	}()

	return deadline, func() { cancel(nil) }
}

// LocalStartupReader confirms the first byte of an on-host file before the
// source is handed to the client or encoder.
type LocalStartupReader interface {
	ReadLocalStartup(context.Context) error
}

func ReadLocalStartupByte(src MediaSource) error {
	if src.Size() <= 0 {
		return nil
	}
	var b [1]byte
	n, err := src.ReadAt(b[:], 0)
	if err != nil || n != len(b) {
		return errors.Join(ErrSourceUnavailable, err)
	}
	return nil
}

type localFileWatchKey struct{}

// LocalFileWatch knows whether an own file is still being opened, on a disk that may
// sleep. It only tells: the time limits are the startup wait's.
type LocalFileWatch struct{ opening atomic.Int32 }

func WithLocalFileWatch(ctx context.Context, w *LocalFileWatch) context.Context {
	return context.WithValue(ctx, localFileWatchKey{}, w)
}

func (w *LocalFileWatch) Pending() bool { return w.opening.Load() > 0 }

// WatchLocalFile tells the watch of ctx that an own file is being opened until the
// returned func is called.
func WatchLocalFile(ctx context.Context) func() {
	w, _ := ctx.Value(localFileWatchKey{}).(*LocalFileWatch)
	if w == nil {
		return func() {}
	}
	w.opening.Add(1)
	return func() { w.opening.Add(-1) }
}

// The kernel can keep a filesystem call blocked after its waiter leaves.
// Reserve capacity until the physical call and any late cleanup finish.
var localStartupWorkers = make(chan struct{}, 32)

// LocalStartupLimit is how long a playback start waits for an own file to open
// or to deliver its first byte. A sleeping disk takes 10 to 15 seconds, also
// behind a FUSE mount like Unraid's. A mount that hangs may take for ever.
const LocalStartupLimit = 15 * time.Second

func RunLocalStartupIO[T any](ctx context.Context, checkRoot func() error, cleanup func(T), call func() (T, error)) (value T, err error) {
	if err := ctx.Err(); err != nil {
		return value, err
	}
	defer WatchLocalFile(ctx)()
	finish, active := beginLocalStartupIO(ctx)
	if !active {
		if err := ctx.Err(); err != nil {
			return value, err
		}
		return call()
	}
	defer finish()
	select {
	case localStartupWorkers <- struct{}{}:
	default:
		return value, ErrStreamLimit
	}
	limit := time.NewTimer(LocalStartupLimit)
	defer limit.Stop()
	return runLocalIO(ctx, localStartupWorkers, limit.C, checkRoot, cleanup, call)
}

// RunBoundedLocalIO gives optional file reads their own slots. Waiting for
// a slot and reading the file share one local startup limit.
func RunBoundedLocalIO[T any](ctx context.Context, workers chan struct{}, call func(context.Context) (T, error)) (value T, err error) {
	ctx, cancel := context.WithTimeout(ctx, LocalStartupLimit)
	defer cancel()
	select {
	case workers <- struct{}{}:
	case <-ctx.Done():
		return value, ctx.Err()
	}
	return runLocalIO(ctx, workers, nil, nil, nil, func() (T, error) {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		return call(ctx)
	})
}

// A late call keeps its slot through cleanup.
func runLocalIO[T any](ctx context.Context, workers chan struct{}, limit <-chan time.Time, checkRoot func() error, cleanup func(T), call func() (T, error)) (value T, err error) {
	type outcome struct {
		value T
		err   error
	}
	result := make(chan outcome)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer func() { <-workers }()
		value, err := call()
		select {
		case result <- outcome{value, err}:
		case <-done:
			if cleanup != nil && err == nil {
				cleanup(value)
			}
		}
	}()
	var ticks <-chan time.Time
	if checkRoot != nil {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		select {
		case r := <-result:
			return r.value, r.err
		case <-ctx.Done():
			return value, ctx.Err()
		case <-limit:
			return value, fmt.Errorf("%w: the file did not answer within %s", ErrSourceUnavailable, LocalStartupLimit)
		case <-ticks:
			if err := checkRoot(); err != nil {
				return value, err
			}
		}
	}
}
