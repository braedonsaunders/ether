package store

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

// Online work is writing whose size follows the data: a derived-table
// backfill, an upgrade of existing rows, the retirement of an old table.
// None of it may run before the server is listening, and none of it may hold
// the writer for longer than one bounded chunk.
//
// A unit of work is an OnlineStep. Each call does one bounded chunk inside a
// transaction and reports whether anything is left. The work keeps its own
// progress in the database, committed with the chunk, so a step can resume
// after a restart and can run on any node that shares the database.
//
//   - SubmitOnlineWork queues work. It never runs it and never blocks, so it
//     is safe in a request, under a lock and before the server listens.
//   - RegisterOnlineSource names an owner of durable progress. The serving
//     loop asks each source to submit its unfinished work when it starts.
//   - ServeOnlineWork runs what is queued, one step per background-writer
//     transaction. The server calls it once it is listening.
//   - DrainOnlineWork runs or waits for everything queued. Tests and offline
//     tools use it; a server never does.
type OnlineStep func(ctx context.Context, tx *sql.Tx) (done bool, err error)

// OnlineSource submits the work its durable progress shows as unfinished.
// It may read a bounded number of rows and must not write.
type OnlineSource func(ctx context.Context, db *sql.DB) error

// A failed step is retried after a delay that doubles up to this cap. Work
// is never dropped: its progress is durable and only a step can finish it.
const onlineRetryCap = time.Minute

type onlineWork struct {
	mu      sync.Mutex
	order   []string
	steps   map[string]OnlineStep
	failed  map[string]int
	retryAt map[string]time.Time
	running string
	again   bool
	serving bool
	wake    chan struct{}
	changed chan struct{}
}

var (
	onlineWorks     sync.Map // *sql.DB -> *onlineWork
	onlineSourcesMu sync.Mutex
	onlineSources   []namedOnlineSource
)

type namedOnlineSource struct {
	name   string
	resume OnlineSource
}

func onlineWorkOf(db *sql.DB) *onlineWork {
	if w, ok := onlineWorks.Load(db); ok {
		return w.(*onlineWork)
	}
	w, _ := onlineWorks.LoadOrStore(db, &onlineWork{
		steps: make(map[string]OnlineStep), failed: make(map[string]int), retryAt: make(map[string]time.Time),
		wake: make(chan struct{}, 1), changed: make(chan struct{}),
	})
	return w.(*onlineWork)
}

// RegisterOnlineSource adds a source of unfinished work. Call it from init.
func RegisterOnlineSource(name string, resume OnlineSource) {
	onlineSourcesMu.Lock()
	defer onlineSourcesMu.Unlock()
	onlineSources = append(onlineSources, namedOnlineSource{name, resume})
}

// SubmitOnlineWork queues the resumable work named key for db. A key that is
// already queued keeps its place. A key that is running is queued once more,
// because the caller may have committed state the running step has passed.
func SubmitOnlineWork(db *sql.DB, key string, step OnlineStep) {
	if db == nil || key == "" || step == nil {
		return
	}
	w := onlineWorkOf(db)
	w.mu.Lock()
	switch _, queued := w.steps[key]; {
	case key == w.running:
		w.again = true
	case !queued:
		w.order = append(w.order, key)
	}
	w.steps[key] = step
	w.mu.Unlock()
	w.signal()
}

// ServeOnlineWork resumes unfinished work and then runs the queue until ctx
// ends, one step at a time and in turn, so a short unit does not wait for a
// long one to finish. report receives each failure; it may be nil.
func ServeOnlineWork(ctx context.Context, db *sql.DB, report func(key string, err error)) {
	if db == nil {
		return
	}
	if report == nil {
		report = func(string, error) {}
	}
	w := onlineWorkOf(db)
	w.mu.Lock()
	w.serving = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.serving = false
		w.changedLocked()
		w.mu.Unlock()
	}()
	if !resumeOnlineSources(ctx, db, report) {
		return
	}
	for ctx.Err() == nil {
		key, step, wait := w.take(time.Now(), false)
		if step == nil {
			if wait <= 0 {
				wait = time.Hour
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-w.wake:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}
		done, err := runOnlineStep(ctx, db, step)
		if err != nil && ctx.Err() == nil {
			report(key, err)
		}
		w.finish(key, done, err)
	}
}

// Every source must answer before the queue runs, so a restart cannot leave
// half-built work waiting for an unrelated trigger.
func resumeOnlineSources(ctx context.Context, db *sql.DB, report func(string, error)) bool {
	onlineSourcesMu.Lock()
	sources := append([]namedOnlineSource(nil), onlineSources...)
	onlineSourcesMu.Unlock()
	for _, source := range sources {
		delay := time.Second
		for {
			err := source.resume(ctx, db)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return false
			}
			report(source.name, err)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
			delay = min(delay*2, onlineRetryCap)
		}
	}
	return ctx.Err() == nil
}

// DrainOnlineWork returns once nothing is queued or running for db. Without a
// serving loop it runs the queue in the caller and returns the first error,
// leaving the failed unit queued.
func DrainOnlineWork(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return nil
	}
	w := onlineWorkOf(db)
	for {
		w.mu.Lock()
		if len(w.order) == 0 && w.running == "" {
			w.mu.Unlock()
			return nil
		}
		if w.serving || w.running != "" {
			changed := w.changed
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
			}
			continue
		}
		w.mu.Unlock()
		key, step, _ := w.take(time.Now(), true)
		if step == nil {
			continue
		}
		done, err := runOnlineStep(ctx, db, step)
		w.finish(key, done, err)
		if err != nil {
			return err
		}
	}
}

func runOnlineStep(ctx context.Context, db *sql.DB, step OnlineStep) (bool, error) {
	var done bool
	err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
		var err error
		done, err = step(ctx, tx)
		return err
	})
	if err != nil {
		return false, err
	}
	// A long run of chunks must not leave the WAL to the next reader. The
	// runtime checkpointer reports its own errors.
	_ = CheckpointBulkWrite(ctx, db)
	return done, nil
}

// take reserves the first unit that is due. now-insensitive callers pass
// ignoreDelay. Without a due unit it returns the wait until the next one.
func (w *onlineWork) take(now time.Time, ignoreDelay bool) (string, OnlineStep, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running != "" {
		return "", nil, 0
	}
	var wait time.Duration
	for i, key := range w.order {
		if at, delayed := w.retryAt[key]; delayed && !ignoreDelay && at.After(now) {
			if until := at.Sub(now); wait == 0 || until < wait {
				wait = until
			}
			continue
		}
		w.order = append(w.order[:i:i], w.order[i+1:]...)
		w.running, w.again = key, false
		return key, w.steps[key], 0
	}
	return "", nil, wait
}

// finish releases key. Unfinished and failed work goes to the back of the
// queue, and so does work that was submitted while it ran.
func (w *onlineWork) finish(key string, done bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running = ""
	switch {
	case err != nil:
		w.failed[key]++
		delay := onlineRetryCap
		if n := w.failed[key]; n < 7 {
			delay = time.Second << (n - 1)
		}
		w.retryAt[key] = time.Now().Add(delay)
		w.order = append(w.order, key)
	case !done || w.again:
		delete(w.failed, key)
		delete(w.retryAt, key)
		w.order = append(w.order, key)
	default:
		delete(w.failed, key)
		delete(w.retryAt, key)
		delete(w.steps, key)
	}
	w.again = false
	w.changedLocked()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *onlineWork) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *onlineWork) changedLocked() {
	close(w.changed)
	w.changed = make(chan struct{})
}
