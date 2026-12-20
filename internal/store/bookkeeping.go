package store

import (
	"context"
	"database/sql"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// BookkeepingKey identifies replaceable observations. Keys from different
// producers must use distinct kinds.
type BookkeepingKey struct {
	Kind string
	ID   string
}

type BookkeepingWrite struct {
	Value      any
	ObservedAt int64
	// Apply must be idempotent and use only the supplied transaction.
	Apply     func(context.Context, *sql.Tx) error
	Committed func()
	// CommitGroup runs a shared post-commit action once per transaction.
	CommitGroup string
}

type bookkeepingWriter struct {
	db       *sql.DB
	mu       sync.Mutex
	applying chan struct{}
	pending  map[BookkeepingKey]*BookkeepingWrite
	closed   bool
	dropped  int
	stop     chan context.Context
	done     chan struct{}
}

var bookkeepingWriters sync.Map // *sql.DB -> *bookkeepingWriter

// TrackBookkeeping starts the shared writer. Drain it before closing db.
func TrackBookkeeping(db *sql.DB) func() {
	w := &bookkeepingWriter{
		db: BackgroundDB(db), pending: make(map[BookkeepingKey]*BookkeepingWrite), applying: make(chan struct{}, 1),
		stop: make(chan context.Context, 1), done: make(chan struct{}),
	}
	bookkeepingWriters.Store(db, w)
	go w.run()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		w.stop <- ctx
		<-w.done
		bookkeepingWriters.Delete(db)
	}
}

func HasBookkeeping(db *sql.DB) bool {
	_, ok := bookkeepingWriters.Load(db)
	return ok
}

// QueueBookkeeping replaces the pending observation for key. The memory
// lock is never held while taking a database connection or writing.
func QueueBookkeeping(db *sql.DB, key BookkeepingKey, write BookkeepingWrite) bool {
	entry, ok := bookkeepingWriters.Load(db)
	if !ok {
		return false
	}
	w := entry.(*bookkeepingWriter)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	if len(w.pending) >= DefaultOutboxCap && w.pending[key] == nil {
		w.dropped++
		return false
	}
	if prior := w.pending[key]; prior == nil || write.ObservedAt >= prior.ObservedAt {
		w.pending[key] = &write
	}
	return true
}

// PendingBookkeeping exposes an observation before it reaches durable storage.
func PendingBookkeeping(db *sql.DB, key BookkeepingKey) (any, bool) {
	entry, ok := bookkeepingWriters.Load(db)
	if !ok {
		return nil, false
	}
	w := entry.(*bookkeepingWriter)
	w.mu.Lock()
	defer w.mu.Unlock()
	if pending := w.pending[key]; pending != nil {
		return pending.Value, true
	}
	return nil, false
}

// PendingBookkeepingValues snapshots the pending values of one kind before a
// caller reads the corresponding table.
func PendingBookkeepingValues(db *sql.DB, kind string) map[string]any {
	entry, ok := bookkeepingWriters.Load(db)
	if !ok {
		return nil
	}
	w := entry.(*bookkeepingWriter)
	w.mu.Lock()
	defer w.mu.Unlock()
	values := make(map[string]any)
	for key, pending := range w.pending {
		if key.Kind == kind {
			values[key.ID] = pending.Value
		}
	}
	return values
}

// FlushBookkeeping publishes the selected pending records before a command
// that needs durable state (for example, claiming an interaction receipt).
func FlushBookkeeping(ctx context.Context, db *sql.DB, keys []BookkeepingKey) error {
	entry, ok := bookkeepingWriters.Load(db)
	if !ok || len(keys) == 0 {
		return nil
	}
	w := entry.(*bookkeepingWriter)
	w.mu.Lock()
	batch := make([]bookkeepingEntry, 0, len(keys))
	for _, key := range keys {
		if write := w.pending[key]; write != nil {
			batch = append(batch, bookkeepingEntry{key, write})
		}
	}
	w.mu.Unlock()
	return w.apply(ctx, batch)
}

func (w *bookkeepingWriter) run() {
	defer close(w.done)
	timer := time.NewTicker(250 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			w.flush(ctx)
			cancel()
		case ctx := <-w.stop:
			w.flush(ctx)
			w.mu.Lock()
			remaining := len(w.pending)
			w.mu.Unlock()
			if remaining > 0 {
				slog.Warn("bookkeeping writes pending at shutdown", "count", remaining)
			}
			return
		}
	}
}

type bookkeepingEntry struct {
	key   BookkeepingKey
	write *BookkeepingWrite
}

func (w *bookkeepingWriter) flush(ctx context.Context) {
	w.mu.Lock()
	snapshot := make([]bookkeepingEntry, 0, len(w.pending))
	for key, write := range w.pending {
		snapshot = append(snapshot, bookkeepingEntry{key: key, write: write})
	}
	dropped := w.dropped
	w.dropped = 0
	w.mu.Unlock()
	if dropped > 0 {
		slog.Warn("bookkeeping queue full", "dropped", dropped)
	}
	sort.Slice(snapshot, func(i, j int) bool {
		a, b := snapshot[i].key, snapshot[j].key
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.ID < b.ID
	})
	const batchSize = 128
	for start := 0; start < len(snapshot) && ctx.Err() == nil; start += batchSize {
		batch := snapshot[start:min(start+batchSize, len(snapshot))]
		if err := w.apply(ctx, batch); err != nil {
			if IsUnavailable(err) || IsDatabaseWriteContention(err) || ctx.Err() != nil {
				return
			}
			// Isolate a bad observation so unrelated kinds can still commit.
			for i := range batch {
				if ctx.Err() != nil {
					return
				}
				if err := w.apply(ctx, batch[i:i+1]); err != nil {
					slog.Debug("bookkeeping write pending", "kind", batch[i].key.Kind, "err", err)
				}
			}
		}
	}
}

func (w *bookkeepingWriter) apply(ctx context.Context, batch []bookkeepingEntry) error {
	select {
	case w.applying <- struct{}{}:
		defer func() { <-w.applying }()
	case <-ctx.Done():
		return ctx.Err()
	}
	// A command or an earlier flush may have published the same work
	// while this snapshot was waiting to take its turn.
	w.mu.Lock()
	current := make([]bookkeepingEntry, 0, len(batch))
	for _, entry := range batch {
		if w.pending[entry.key] == entry.write {
			current = append(current, entry)
		}
	}
	w.mu.Unlock()
	if len(current) == 0 {
		return nil
	}
	batch = current
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, entry := range batch {
		if err := entry.write.Apply(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.mu.Lock()
	for _, entry := range batch {
		if w.pending[entry.key] == entry.write {
			delete(w.pending, entry.key)
		}
	}
	w.mu.Unlock()
	called := make(map[string]bool)
	for _, entry := range batch {
		group := entry.write.CommitGroup
		if entry.write.Committed != nil && (group == "" || !called[group]) {
			entry.write.Committed()
			if group != "" {
				called[group] = true
			}
		}
	}
	return nil
}
