package store

import (
	"bytes"
	"container/list"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

// SQLite has one writer. Left to SQLite, connections that want to write at
// the same moment poll the lock with growing sleeps (up to 100 ms each), so
// a waiter can sleep well past the moment the lock came free, and a burst of
// writers starves whoever arrived first. writeGate makes this process's
// writers to one database file take turns in Go instead: a writer waits
// on a channel and runs as soon as the previous one finishes. Reads never
// wait on it. Another process writing the same file is still handled by
// SQLite's busy_timeout.
//
// A writer takes its turn before it takes a connection from the read/write
// pool (see sqliteConns), so the writers queued here hold no connection.
// The exception is a caller that pinned a connection (sql.Conn) and has
// already run something on it: its connection-local state has to stay with
// the write, so it waits with that one connection.
type writeGate struct {
	slot chan struct{}
	// The slot stays reserved during handoff. Waiters of the same
	// priority run in arrival order.
	foreground, background list.List
	foregroundSequence     uint64
	foregroundThrough      uint64
	// bg is the admission slots for background chunk writers (see
	// BackgroundWrite). Nil on a gate built without them: no limit.
	bg chan struct{}
	// pausedUntil, while a maintenance rewrite holds the gate (pause),
	// is how long a writer waits for it instead of writeGateWait.
	pausedUntil time.Time
	// maintRefs counts maintenance holds (MaintenanceHold, migration):
	// startup work that writes through the gate itself in many steps.
	// While any hold is active, other writers queue until maintUntil
	// instead of failing at writeGateWait. Unlike pausedUntil it is not
	// cleared by a holder's release, only when the last hold ends.
	maintRefs   int
	maintUntil  time.Time
	mu          sync.Mutex
	yieldIndex  context.CancelCauseFunc
	holder      string
	started     time.Time
	watchdog    *time.Timer
	ioErrors    int64
	lastIOError *sqliteIOError
	// online is the upgrade work this database file's last open left for
	// after the server listens; nil when there is none (see online_upgrade.go).
	online atomic.Pointer[onlineUpgrade]
	// snapshot is the copy of the database from before an online upgrade
	// while it is still being written (see premigrate_online.go).
	snapshot atomic.Pointer[fencedSnapshot]
	// work counts the pages each statement reads while a test accounts for
	// the work an open does (see sqlite_work.go).
	work atomic.Pointer[sqliteWork]
}

// queueWaitLocked is how long a new writer waits for the gate: the plain
// busy wait, or until a pause/maintenance deadline when one runs longer.
func (g *writeGate) queueWaitLocked() time.Duration {
	wait := max(writeGateWait, time.Until(g.pausedUntil))
	if g.maintRefs > 0 {
		wait = max(wait, time.Until(g.maintUntil))
	}
	return wait
}

// queueRemainingLocked is how much longer a writer whose wait just
// elapsed keeps queueing because a pause or maintenance hold is still
// running; zero once neither deadline is in the future.
func (g *writeGate) queueRemainingLocked() time.Duration {
	rem := time.Until(g.pausedUntil)
	if g.maintRefs > 0 {
		rem = max(rem, time.Until(g.maintUntil))
	}
	return rem
}

func (g *writeGate) beginMaintenance(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.maintRefs++
	if until.After(g.maintUntil) {
		g.maintUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) extendMaintenance(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.maintRefs > 0 && until.After(g.maintUntil) {
		g.maintUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) endMaintenance() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.maintRefs--
	if g.maintRefs <= 0 {
		g.maintRefs, g.maintUntil = 0, time.Time{}
	}
	g.mu.Unlock()
}

// writeGateWait matches busy_timeout: a writer that waits longer fails the
// way SQLite would have.
const writeGateWait = 10 * time.Second

var errWriteGateTimeout = errors.New("database is locked (waited 10s for this process's other writer)")

// IsWriteContention recognises writer contention and deadlines for callers
// whose operation is already scoped to a write.
func IsWriteContention(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || IsDatabaseWriteContention(err)
}

var errWriterWait = errors.New("waiting for a database writer")

// IsDatabaseWriteContention requires evidence from the database boundary.
// A bare deadline may come from an unrelated operation, such as a provider read.
func IsDatabaseWriteContention(err error) bool {
	if err == nil {
		return false
	}
	if err == errWriterWait {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		// The gate attaches its original deadline as a second cause.
		if slices.Contains(e.Unwrap(), errWriterWait) {
			return true
		}
		for _, cause := range e.Unwrap() {
			if !IsDatabaseWriteContention(cause) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return errors.Is(err, errWriterWait) || IsDatabaseWriteContention(e.Unwrap())
	}
	msg := err.Error()
	return err == errWriteGateTimeout || strings.Contains(msg, "database is locked") || strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "SQLITE_LOCKED")
}

func writerWaitError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", errWriterWait, err)
	}
	return err
}

var (
	gatesMu sync.Mutex
	gates   = map[string]*writeGate{}
)

// gateFor returns the gate shared by every connection to the database a
// DSN names. In-memory databases are private to their connection and
// ungated.
func gateFor(dsn string) *writeGate {
	path, params, _ := strings.Cut(dsn, "?")
	if uri, ok := strings.CutPrefix(path, "file:"); ok {
		options, _ := url.ParseQuery(params)
		if options.Get("mode") == "memory" {
			return nil
		}
		// SQLite decodes the path in a file URI and accepts localhost.
		if strings.HasPrefix(uri, "//localhost/") {
			uri = strings.TrimPrefix(uri, "//localhost")
		}
		if decoded, err := url.PathUnescape(uri); err == nil {
			uri = decoded
		}
		path = uri
	}
	if path == "" || path == ":memory:" {
		return nil
	}
	if abs, err := filepath.Abs(filepath.FromSlash(path)); err == nil {
		path = abs
	}
	gatesMu.Lock()
	defer gatesMu.Unlock()
	g := gates[path]
	if g == nil {
		g = &writeGate{slot: make(chan struct{}, 1), bg: make(chan struct{}, backgroundWriters)}
		gates[path] = g
	}
	return g
}

// backgroundWriters bounds how many of the batch writers that call
// BackgroundWrite stand in the gate's background queue at once; the rest
// wait for a place in it. Neither wait holds a connection.
const backgroundWriters = 2

// SQLiteWAL reports whether readers and a write transaction can run in parallel.
func SQLiteWAL(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil || DialectOf(db) != SQLite {
		return false, nil
	}
	var mode string
	err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	return strings.EqualFold(mode, "wal"), err
}

// BackgroundWrite admits a background batch writer (a chunked plugin-item,
// payload or guide transaction) to queue at db's write gate. Call it before
// BeginTx and call the returned func once the transaction has ended.
// Foreground writers do not call it. On PostgreSQL and in-memory databases
// it admits at once.
func BackgroundWrite(ctx context.Context, db *sql.DB) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := gateOfDB(ctx, db)
	if g == nil || g.bg == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if err := g.admitBackground(ctx); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(g.endBackground) }, nil
}

// RunBackgroundTx admits one batch, which then takes its turn at the gate
// and only after that a connection. The batch gives up its writer turn at
// commit or rollback.
func RunBackgroundTx(ctx context.Context, db *sql.DB, write func(*sql.Tx) error) error {
	release, err := BackgroundWrite(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	tx, err := db.BeginTx(WithSQLiteBackgroundWriter(ctx), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (g *writeGate) admitBackground(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case g.bg <- struct{}{}:
		return nil
	default:
	}
	if finish := trackQueryWait(ctx, backgroundAdmission); finish != nil {
		defer finish()
	}
	select {
	case g.bg <- struct{}{}:
		return nil
	case <-ctx.Done():
		return writerWaitError(ctx.Err())
	}
}

func (g *writeGate) endBackground() { <-g.bg }

// ErrWriteGateBusy is the error of a write run under
// WithoutSQLiteWriterWait while this process's other writer holds the
// gate: the write did not queue. A write that queued and reached its
// deadline matches it too, together with context.DeadlineExceeded.
var ErrWriteGateBusy = errWriterWait

type noSQLiteWriterWaitKey struct{}

// WithoutSQLiteWriterWait makes this context fail immediately when this
// process already holds the SQLite writer gate. PostgreSQL is unaffected.
func WithoutSQLiteWriterWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, noSQLiteWriterWaitKey{}, true)
}

type sqliteWriterTurnKey struct{}

// WithSQLiteWriterTurn keeps an independent background write in the
// queue until it gets a turn or its owner cancels. SQLite still enforces its
// native busy timeout for contention from other processes.
func WithSQLiteWriterTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, sqliteWriterTurnKey{}, true)
}

type sqliteBackgroundWriterKey struct{}

// WithSQLiteBackgroundWriter queues a transaction behind foreground
// writers without interrupting the transaction holding the slot.
func WithSQLiteBackgroundWriter(ctx context.Context) context.Context {
	return WithSQLiteWriterTurn(context.WithValue(ctx, sqliteBackgroundWriterKey{}, true))
}

// SQLiteBackgroundWriter reports whether ctx was marked by
// WithSQLiteBackgroundWriter.
func SQLiteBackgroundWriter(ctx context.Context) bool {
	return ctx.Value(sqliteBackgroundWriterKey{}) != nil
}

type sqliteYieldIndexKey struct{}

type writerWaiter struct {
	ready    chan struct{}
	sequence uint64
}

// takeSlotLocked reserves a free gate. release hands the existing slot
// directly to a waiter before unlocking, so a new arrival cannot barge.
func (g *writeGate) takeSlotLocked() bool {
	select {
	case g.slot <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g *writeGate) tryAcquire() bool {
	g.mu.Lock()
	taken := g.takeSlotLocked()
	g.mu.Unlock()
	if taken {
		g.held(nil)
	}
	return taken
}

func (g *writeGate) acquire(ctx context.Context) (err error) {
	if err := ctx.Err(); err != nil {
		return writerWaitError(err)
	}
	start := time.Now()
	lowPriority := ctx.Value(sqliteBackgroundWriterKey{}) != nil
	yield, _ := ctx.Value(sqliteYieldIndexKey{}).(context.CancelCauseFunc)
	g.mu.Lock()
	if g.takeSlotLocked() {
		g.mu.Unlock()
		g.held(yield)
		return nil
	}
	if ctx.Value(noSQLiteWriterWaitKey{}) != nil {
		g.mu.Unlock()
		return errWriterWait
	}
	queue := &g.foreground
	if lowPriority {
		queue = &g.background
	}
	waiter := writerWaiter{ready: make(chan struct{})}
	if !lowPriority {
		g.foregroundSequence++
		waiter.sequence = g.foregroundSequence
	}
	entry := queue.PushBack(waiter)
	if !lowPriority {
		g.yieldIndexLocked()
	}
	prior, priorStart := g.holder, g.started
	wait := g.queueWaitLocked()
	g.mu.Unlock()
	defer func() {
		if err == nil {
			return
		}
		g.mu.Lock()
		select {
		case <-waiter.ready:
			// Cancellation raced with handoff. Pass the reservation on.
			g.handoffLocked()
		default:
			queue.Remove(entry)
		}
		g.mu.Unlock()
	}()
	if finish := trackQueryWait(ctx, writerGate); finish != nil {
		defer finish()
	}
	var deadline <-chan time.Time
	var timer *time.Timer
	if ctx.Value(sqliteWriterTurnKey{}) == nil {
		timer = time.NewTimer(wait)
		defer timer.Stop()
		deadline = timer.C
	}
	for {
		select {
		case <-waiter.ready:
			if err := ctx.Err(); err != nil {
				return writerWaitError(err)
			}
			g.held(yield)
			wait := time.Since(start)
			args := []any{"wait", wait}
			if prior != "" && !priorStart.IsZero() {
				args = append(args, "holder_at_start", prior, "holder_age_at_start", max(0, start.Sub(priorStart)))
			}
			if wait >= time.Second {
				storeLog().Warn("sqlite writer waited", args...)
			} else if wait >= 20*time.Millisecond {
				if debuggate.Enabled(ctx, slog.Default()) {
					storeLog().DebugContext(ctx, "sqlite writer waited", args...)
				} else {
					storeLog().DebugContext(ctx, "sqlite writer waited", "wait", wait)
				}
			}
			return nil
		case <-ctx.Done():
			g.logHolder(time.Since(start))
			return writerWaitError(ctx.Err())
		case <-deadline:
			g.mu.Lock()
			rem := g.queueRemainingLocked()
			g.mu.Unlock()
			if rem > 0 {
				timer.Reset(rem)
				continue
			}
			g.logHolder(time.Since(start))
			return errWriteGateTimeout
		}
	}
}

// handoffLocked runs after a release or a canceled reservation.
func (g *writeGate) handoffLocked() {
	queue := &g.foreground
	if g.background.Len() == 0 {
		g.foregroundThrough = 0
	} else {
		// Only the foreground writers already waiting at the start of
		// this round go ahead of the next background writer.
		if g.foregroundThrough == 0 && g.foreground.Len() > 0 {
			g.foregroundThrough = g.foreground.Back().Value.(writerWaiter).sequence
		}
		first := g.foreground.Front()
		if first == nil || first.Value.(writerWaiter).sequence > g.foregroundThrough {
			queue = &g.background
			g.foregroundThrough = 0
		}
	}
	if first := queue.Front(); first != nil {
		waiter := queue.Remove(first).(writerWaiter)
		close(waiter.ready)
		return
	}
	<-g.slot
}

// pause takes the gate for a whole-database rewrite (Compact) that SQLite
// runs under its own write lock: this process's writers then queue on the
// gate, in order, for up to until, instead of failing on busy_timeout
// after 10 s. release ends the pause.
func (g *writeGate) pause(ctx context.Context, until time.Time) (release func(), err error) {
	if err := g.acquire(WithSQLiteWriterTurn(ctx)); err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.pausedUntil = until
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		g.pausedUntil = time.Time{}
		g.mu.Unlock()
		g.release()
	}, nil
}

// A foreground writer requests cancellation, but the index still owns the
// gate until SQLite finishes commit or rollback and the usual handoff runs.
func (g *writeGate) yieldIndexLocked() {
	if g.yieldIndex != nil {
		g.yieldIndex(ErrWriteGateBusy)
		g.yieldIndex = nil
	}
}

func (g *writeGate) held(yield context.CancelCauseFunc) {
	var pcs [32]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	label := "unknown"
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "/ether/internal/") && !strings.Contains(frame.Function, "/ether/internal/store.") {
			label = frame.Function
			break
		}
		if !more {
			break
		}
	}
	// runtime.Stack identifies the acquiring goroutine. Keep its call
	// frames as a fallback if database/sql hands rollback to another goroutine.
	var header [128]byte
	nHeader := runtime.Stack(header[:], false)
	id, _, _ := bytes.Cut(header[:nHeader], []byte(" ["))
	started := time.Now()
	g.mu.Lock()
	g.yieldIndex = yield
	// A writer can enqueue before the new holder publishes the hook.
	// A fairness round can also hand off to us with foreground queued.
	if g.foreground.Len() != 0 {
		g.yieldIndexLocked()
	}
	g.holder, g.started = label, started
	g.watchdog = time.AfterFunc(writerStallThreshold, func() {
		g.logStall(label, started, string(id), pcs[:n])
	})
	g.mu.Unlock()
}

const writerStallThreshold = 30 * time.Second

func (g *writeGate) logStall(holder string, started time.Time, goroutine string, callers []uintptr) {
	g.mu.Lock()
	active := !started.IsZero() && g.started == started
	g.mu.Unlock()
	if !active {
		return
	}
	duration := time.Since(started)
	var stack string
	for size := 64 << 10; size <= 4<<20; size *= 2 {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		for _, trace := range bytes.Split(buf[:n], []byte("\n\n")) {
			if bytes.HasPrefix(trace, []byte(goroutine+" [")) {
				stack = string(trace)
				break
			}
		}
		if stack != "" || n < size {
			break
		}
	}
	var acquired strings.Builder
	frames := runtime.CallersFrames(callers)
	for {
		frame, more := frames.Next()
		acquired.WriteString(frame.Function + "\n\t" + frame.File + ":" + strconv.Itoa(frame.Line) + "\n")
		if !more {
			break
		}
	}
	storeLog().Warn("sqlite writer stalled", "holder", holder, "duration", duration, "stack", stack, "acquired_at", acquired.String())
}

func (g *writeGate) logHolder(wait time.Duration) {
	if wait < time.Second {
		return
	}
	g.mu.Lock()
	label, started := g.holder, g.started
	g.mu.Unlock()
	if !started.IsZero() {
		storeLog().Warn("sqlite writer blocked", "wait", wait, "holder", label, "held", time.Since(started))
	}
}

// extendHeld lets a known long maintenance transaction (CreateIndexAnalyzed,
// analyzeFull) that already holds the gate keep in-process writers queued up
// to until, subject to each caller's own context deadline, instead of failing
// at writeGateWait (10 s). release clears pausedUntil when the holder finishes.
func (g *writeGate) extendHeld(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if until.After(g.pausedUntil) {
		g.pausedUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) release() {
	g.mu.Lock()
	label, started := g.holder, g.started
	if g.watchdog != nil {
		g.watchdog.Stop()
		g.watchdog = nil
	}
	g.holder, g.started = "", time.Time{}
	g.yieldIndex = nil
	g.pausedUntil = time.Time{}
	g.handoffLocked()
	g.mu.Unlock()
	if started.IsZero() {
		return
	}
	elapsed := time.Since(started)
	writeGateHolds.add(elapsed)
	if elapsed >= time.Second {
		storeLog().Warn("sqlite writer held", "holder", label, "duration", elapsed)
	} else if elapsed >= 50*time.Millisecond && debuggate.Enabled(context.Background(), slog.Default()) {
		storeLog().Debug("sqlite writer held", "holder", label, "duration", elapsed)
	}
}

// WriteGateHolds is how often and how long this process's SQLite writers
// held the write gate, for benchmarks (etherperf syncbench). Buckets count
// holds under 1, 5, 20, 100 and 1000 ms and over.
type WriteGateHolds struct {
	Holds   int64
	Held    time.Duration
	Max     time.Duration
	Buckets [6]int64
}

var writeGateHolds gateHoldStats

type gateHoldStats struct {
	mu sync.Mutex
	s  WriteGateHolds
}

var gateHoldBounds = [5]time.Duration{time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 100 * time.Millisecond, time.Second}

func (g *gateHoldStats) add(d time.Duration) {
	b := len(gateHoldBounds)
	for i, bound := range gateHoldBounds {
		if d < bound {
			b = i
			break
		}
	}
	g.mu.Lock()
	g.s.Holds++
	g.s.Held += d
	g.s.Max = max(g.s.Max, d)
	g.s.Buckets[b]++
	g.mu.Unlock()
}

// ResetWriteGateHolds starts the counts again.
func ResetWriteGateHolds() {
	writeGateHolds.mu.Lock()
	writeGateHolds.s = WriteGateHolds{}
	writeGateHolds.mu.Unlock()
}

// ReadWriteGateHolds returns the write-gate holds since the last reset.
func ReadWriteGateHolds() WriteGateHolds {
	writeGateHolds.mu.Lock()
	defer writeGateHolds.mu.Unlock()
	return writeGateHolds.s
}

// writes reports whether SQL takes SQLite's writer gate.
func writes(query string) bool {
	return classifySQL(query, false)&sqliteWriter != 0
}

// gatedTx releases the gate when its transaction ends.
type gatedTx struct {
	driver.Tx
	conn *stmtConn
}

func (t gatedTx) Commit() error {
	defer t.conn.endTx()
	return t.conn.txGate.observeIO(t.Tx.Commit())
}

func (t gatedTx) Rollback() error {
	defer t.conn.endTx()
	return t.conn.txGate.observeIO(t.Tx.Rollback())
}

// gatedRows releases the gate when a writing query's rows are closed
// (INSERT ... RETURNING).
type gatedRows struct {
	rowsExtras
	release func()
	once    sync.Once
}

func (r *gatedRows) Close() error {
	err := r.Rows.Close()
	r.once.Do(r.release)
	return err
}
