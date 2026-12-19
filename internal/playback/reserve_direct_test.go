package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// recordingReserveEngine reports each reserve request and, unless finish is
// set, holds it until the reserve is cancelled, so no request finishes on
// its own. With finish set a request returns at once: the next of results,
// then result; errExpire ends the run's deadline first. With replies set a
// request returns whatever the test sends on the channel it publishes
// there, whether or not the run was cancelled meanwhile.
type recordingReserveEngine struct {
	core.Engine
	calls   chan prefetchCall
	finish  bool
	replies chan chan error
	mu      sync.Mutex
	results []error
	result  error
	plain   atomic.Int32 // requests through Prefetch
	durable atomic.Int32 // requests through DurablePrefetch
}

// errExpire, as a scripted result, expires the run's deadline (see
// expiringTimeout) and returns what the run's context then reports.
var errExpire = errors.New("expire the run's deadline")

// errKeptThenExpire, as a scripted result, confirms the request and then
// expires the run's deadline: the deadline falls between two slices.
var errKeptThenExpire = errors.New("confirm, then expire the run's deadline")

func (e *recordingReserveEngine) Prefetch(ctx context.Context, id string, _ []byte, off, length int64) error {
	e.plain.Add(1)
	return e.serve(ctx, id, off, length)
}

func (e *recordingReserveEngine) serve(ctx context.Context, id string, off, length int64) error {
	e.calls <- prefetchCall{ReleaseID: id, Offset: off, Length: length}
	if e.replies != nil {
		reply := make(chan error)
		e.replies <- reply
		if err := <-reply; err != errExpire {
			return err
		}
		if x, ok := ctx.(*expiringContext); ok {
			x.end(context.DeadlineExceeded)
		}
		return ctx.Err()
	}
	if !e.finish {
		<-ctx.Done()
		return ctx.Err()
	}
	e.mu.Lock()
	err := e.result
	if len(e.results) > 0 {
		err, e.results = e.results[0], e.results[1:]
	}
	e.mu.Unlock()
	if err == errExpire || err == errKeptThenExpire {
		if x, ok := ctx.(*expiringContext); ok {
			x.end(context.DeadlineExceeded)
		}
		if err == errKeptThenExpire {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

// expiringContext is a run context whose deadline the test ends by
// ordering (errExpire), not by a timer.
type expiringContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	err      error
}

func (c *expiringContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *expiringContext) Done() <-chan struct{}       { return c.done }
func (c *expiringContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *expiringContext) end(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

// recordTimeouts installs a reserveTimeout that reports each run's timeout.
func recordTimeouts(h *harness) <-chan time.Duration {
	applied := make(chan time.Duration, 64)
	h.m.reserveTimeout = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		applied <- d
		return context.WithTimeout(parent, d)
	}
	return applied
}

// expiringTimeout is installed as Manager.reserveTimeout.
func expiringTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	c := &expiringContext{Context: parent, deadline: time.Now().Add(timeout), done: make(chan struct{})}
	stop := context.AfterFunc(parent, func() { c.end(parent.Err()) })
	return c, func() { stop(); c.end(context.Canceled) }
}

// durableReserveEngine adds the durable prefetch the production engines
// have; a plain recordingReserveEngine has none.
type durableReserveEngine struct{ *recordingReserveEngine }

func (e durableReserveEngine) DurablePrefetch(ctx context.Context, id string, _ []byte, off, length int64) error {
	e.durable.Add(1)
	return e.serve(ctx, id, off, length)
}

// limitedCache adds the cache's in-memory UsageLimit to the fake cache,
// whose Usage reports an unlimited budget, and counts its reads.
type limitedCache struct {
	*fakeCache
	limit  int64
	reads  atomic.Int64
	onRead func() // set before the first report
}

func (c *limitedCache) UsageLimit() int64 {
	c.reads.Add(1)
	if c.onRead != nil {
		c.onRead()
	}
	return c.limit
}

// reserveLog captures the Manager's debug log.
type reserveLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *reserveLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *reserveLog) lines(msg string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range strings.Split(l.buf.String(), "\n") {
		if strings.Contains(line, "msg=\""+msg+"\"") {
			out = append(out, line)
		}
	}
	return out
}

func captureReserveLog(h *harness) *reserveLog {
	l := &reserveLog{}
	h.m.log = slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return l
}

// reserveIdle waits until no reserve run holds a worker slot; a run updates
// its window before it gives the slot back.
func reserveIdle(t *testing.T, h *harness) {
	t.Helper()
	waitActive(t, h, 0)
}

// waitActive waits until at most n reserve runs hold a worker slot. The loop
// is bounded by count, not by time.
func waitActive(t *testing.T, h *harness, n int) {
	t.Helper()
	for range 10_000_000 {
		h.m.mu.Lock()
		active := h.m.reserveActive
		h.m.mu.Unlock()
		if active <= n {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("reserve runs never dropped to %d", n)
}

const (
	reserveBps  = 10_000_000 // 80 Mbit/s
	reserveSize = reserveBps * 7200
	reserveWarm = 4 << 20 // warm-start slack before the playhead
	reserveTail = 4 * reserveBps
	reserveAt   = 600 * time.Second
)

// newReserveHarness plays one 80 Mbit/s two-hour file through an engine
// with no durable prefetch, so each run is one request of its planned size.
func newReserveHarness(t *testing.T, cache core.SegmentCache) (*harness, *recordingReserveEngine) {
	t.Helper()
	var e *recordingReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 8)}
		h.testEngine = e
		h.testCache = cache
	})
	return h, e
}

// newDurableReserveHarness is newReserveHarness with the engine's durable
// prefetch, as in production: a direct-play run is confirmed one slice at a
// time, one request per slice.
func newDurableReserveHarness(t *testing.T, cache core.SegmentCache) (*harness, *recordingReserveEngine) {
	t.Helper()
	var e *recordingReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 4096)}
		h.testEngine = durableReserveEngine{e}
		h.testCache = cache
	})
	return h, e
}

// drainCalls returns the requests made so far.
func drainCalls(e *recordingReserveEngine) []prefetchCall {
	var out []prefetchCall
	for {
		select {
		case c := <-e.calls:
			out = append(out, c)
		default:
			return out
		}
	}
}

// plannedSizes reads the planned bytes of each run from the debug log.
func plannedSizes(l *reserveLog) []int64 {
	var out []int64
	for _, line := range l.lines("source reserve planned") {
		var n int64
		if i := strings.Index(line, " bytes="); i >= 0 {
			fmt.Sscan(line[i+len(" bytes="):], &n)
		}
		out = append(out, n)
	}
	return out
}

func reserveHeld(h *harness, id string) (from, until time.Duration, running bool) {
	s := h.m.lookup(id)
	s.reserve.mu.Lock()
	defer s.reserve.mu.Unlock()
	return s.reserve.from, s.reserve.until, s.reserve.running
}

func noReserveRequest(t *testing.T, e *recordingReserveEngine, what string) {
	t.Helper()
	select {
	case c := <-e.calls:
		t.Fatalf("%s requested a reserve %+v", what, c)
	default:
	}
}

func nearDuration(a, b time.Duration) bool {
	d := a - b
	return d >= -time.Microsecond && d <= time.Microsecond
}

func reserveUntil(n int64) time.Duration {
	return reserveAt + time.Duration(float64(n-reserveWarm)/reserveBps*float64(time.Second))
}

// Direct play follows the owner's read-ahead (five minutes by default)
// above the handoff floor. It used to stop at 256 MiB, about 27 s here.
func TestDirectPlayReserveFollowsReadAhead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		minutes *int
		want    time.Duration
	}{
		{name: "default", want: 5 * time.Minute},
		{name: "one minute keeps the floor", minutes: new(1), want: 90 * time.Second},
		{name: "ten minutes", minutes: new(10), want: 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := newReserveHarness(t, nil)
			h.cfg.Cache.PlaybackReadAheadMinutes = tc.minutes
			h.m.SetConfig(h.cfg)
			ps := h.prepare(owner, movieKey, "direct-reserve")
			h.m.PlaybackProgress(owner.ID, "direct-reserve", movieKey, reserveAt, "playing")
			c := <-e.calls
			want := reserveWarm + int64(tc.want/time.Second)*reserveBps + reserveTail
			if c.Length != want || c.Offset != reserveAt.Milliseconds()*reserveBps/1000-reserveWarm {
				t.Fatalf("reserve = %d bytes at %d, want %d bytes", c.Length, c.Offset, want)
			}
			if from, until, _ := reserveHeld(h, ps.ID); from != reserveAt || until != reserveAt+tc.want {
				t.Fatalf("reserve advertised %v..%v, want until %v", from, until, reserveAt+tc.want)
			}
			h.m.Stop(ps.ID)
		})
	}
}

// Remote source activity reaches the same reserve as a frontend timeline.
func TestSourceActivityReserveFollowsReadAhead(t *testing.T) {
	h, e := newReserveHarness(t, nil)
	ps := h.prepare(owner, movieKey, "source-reserve")
	if err := h.m.SourcePlaybackProgress(t.Context(), ps.ID, core.SourceRevision(ps), ps.UserID, ps.ClientID, ps.Key, reserveAt, "playing"); err != nil {
		t.Fatal(err)
	}
	if c := <-e.calls; c.Length != reserveWarm+300*reserveBps+reserveTail {
		t.Fatalf("source activity reserve = %d bytes", c.Length)
	}
	if _, until, _ := reserveHeld(h, ps.ID); until != reserveAt+5*time.Minute {
		t.Fatalf("source activity reserve until %v", until)
	}
	h.m.Stop(ps.ID)
}

// The cache limit is read from UsageLimit when the cache has it, from the
// Usage budget otherwise; one reserve plans a quarter of it, and a cache that
// keeps nothing gets no reserve at all.
func TestDirectPlayReserveTakesItsCacheShare(t *testing.T) {
	budgeted := newFakeCache()
	budgeted.setSizes(1_200_000_000, map[string]int64{})
	for _, tc := range []struct {
		name  string
		cache core.SegmentCache
		want  int64
	}{
		{name: "usage limit", cache: &limitedCache{fakeCache: newFakeCache(), limit: 1_200_000_000}, want: 300_000_000},
		{name: "usage budget", cache: budgeted, want: 300_000_000},
		{name: "limit wins over an unlimited budget", cache: &limitedCache{fakeCache: newFakeCache(), limit: 400_000_000}, want: 100_000_000},
		{name: "unbounded", cache: &limitedCache{fakeCache: newFakeCache(), limit: -1}, want: reserveWarm + 300*reserveBps + reserveTail},
		{name: "retains nothing", cache: &limitedCache{fakeCache: newFakeCache(), limit: 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := newReserveHarness(t, tc.cache)
			ps := h.prepare(owner, movieKey, "share-reserve")
			h.m.PlaybackProgress(owner.ID, "share-reserve", movieKey, reserveAt, "playing")
			if tc.want == 0 {
				if from, until, running := reserveHeld(h, ps.ID); running || until > from {
					t.Fatalf("reserve started with no cache room: %v..%v", from, until)
				}
				noReserveRequest(t, e, "a cache that keeps nothing")
				return
			}
			c := <-e.calls
			if c.Length != tc.want {
				t.Fatalf("reserve = %d bytes, want %d", c.Length, tc.want)
			}
			wantUntil := reserveAt + 5*time.Minute
			if tc.want < reserveWarm+300*reserveBps {
				wantUntil = reserveUntil(tc.want)
			}
			if _, until, _ := reserveHeld(h, ps.ID); !nearDuration(until, wantUntil) {
				t.Fatalf("reserve until %v, want %v (what the planned bytes reach)", until, wantUntil)
			}
			h.m.Stop(ps.ID)
		})
	}
}

// Direct-play reserves share the quarter: a second viewer plans half of it.
func TestDirectPlayReservesShareTheCache(t *testing.T) {
	h, e := newReserveHarness(t, &limitedCache{fakeCache: newFakeCache(), limit: 2_400_000_000})
	first := h.prepare(owner, movieKey, "share-a")
	h.m.PlaybackProgress(owner.ID, "share-a", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 600_000_000 {
		t.Fatalf("first reserve = %d bytes", c.Length)
	}
	second := h.prepare(friend, movieKey, "share-b")
	h.m.PlaybackProgress(friend.ID, "share-b", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 300_000_000 {
		t.Fatalf("second reserve = %d bytes, want half of the first", c.Length)
	}
	h.m.Stop(first.ID)
	h.m.Stop(second.ID)
}

// An encoder session keeps the previous reserve: the handoff floor within
// 256 MiB, whatever the read-ahead and cache share.
func TestEncoderSessionReserveIsUnchanged(t *testing.T) {
	// Direct play would plan a 100 MB share of this cache.
	h, e := newReserveHarness(t, &limitedCache{fakeCache: newFakeCache(), limit: 400_000_000})
	ps := h.prepare(owner, movieKey, "hls-reserve")
	h.tr.addHLS(ps.ID)
	h.m.PlaybackProgress(owner.ID, "hls-reserve", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 256<<20 {
		t.Fatalf("encoder session reserve = %d bytes", c.Length)
	}
	if _, until, _ := reserveHeld(h, ps.ID); !nearDuration(until, reserveUntil(256<<20)) {
		t.Fatalf("encoder session reserve until %v", until)
	}
	h.m.Stop(ps.ID)
}

// A run the cache share cut short covers only its own window. A seek behind
// its start gets a new reserve; a report inside a running window does not.
func TestDirectPlayReserveCoversOnlyItsRun(t *testing.T) {
	h, e := newReserveHarness(t, &limitedCache{fakeCache: newFakeCache(), limit: 1_200_000_000})
	ps := h.prepare(owner, movieKey, "seek-reserve")
	h.m.PlaybackProgress(owner.ID, "seek-reserve", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 300_000_000 {
		t.Fatalf("first reserve = %d bytes", c.Length)
	}
	h.m.PlaybackProgress(owner.ID, "seek-reserve", movieKey, reserveAt+5*time.Second, "playing")
	if from, _, running := reserveHeld(h, ps.ID); from != reserveAt || !running {
		t.Fatalf("a report inside the running window replaced it (from %v)", from)
	}
	back := reserveAt - 100*time.Second
	h.m.PlaybackProgress(owner.ID, "seek-reserve", movieKey, back, "playing")
	if from, _, running := reserveHeld(h, ps.ID); from != back || !running {
		t.Fatalf("seek behind the short run kept its window or started nothing (from %v, running %v)", from, running)
	}
	if c := <-e.calls; c.Length != 300_000_000 {
		t.Fatalf("reserve after the seek = %d bytes", c.Length)
	}
	select {
	case c := <-e.calls:
		t.Fatalf("unexpected extra reserve %+v", c)
	default:
	}
	h.m.Stop(ps.ID)
}

// adaptiveReserveSource reports delivery and supports playback-range
// prefetch, so the reserve takes the adaptive budget path.
type adaptiveReserveSource struct {
	*fakeSource
	calls  chan adaptiveReserveCall
	result error // returned at once when set
	finish bool  // return result (nil included) at once
}

type adaptiveReserveCall struct {
	length   int64
	deadline time.Time
}

func (s *adaptiveReserveSource) SourceDelivery() core.SourceDelivery { return core.SourceDelivery{} }

func (s *adaptiveReserveSource) PrefetchPlaybackRange(ctx context.Context, _, length int64) error {
	deadline, _ := ctx.Deadline()
	s.calls <- adaptiveReserveCall{length: length, deadline: deadline}
	if s.result != nil || s.finish {
		return s.result
	}
	<-ctx.Done()
	return ctx.Err()
}

type adaptiveReserveEngine struct {
	core.Engine
	calls  chan adaptiveReserveCall
	result error
	finish bool
}

func (e *adaptiveReserveEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	src, err := e.Engine.Open(ctx, id, nzb)
	if err != nil {
		return nil, err
	}
	return &adaptiveReserveSource{fakeSource: src.(*fakeSource), calls: e.calls, result: e.result, finish: e.finish}, nil
}

// A delivery-reporting source keeps its adaptive budget and its 18 s
// deadline: with no measured rate the run is 8 MiB whatever the target.
func TestDirectPlayAdaptiveReserveKeepsItsBudget(t *testing.T) {
	var e *adaptiveReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &adaptiveReserveEngine{Engine: h.engine, calls: make(chan adaptiveReserveCall, 8)}
		h.testEngine = e
	})
	log := captureReserveLog(h) // before Prepare starts goroutines that log
	ps := h.prepare(owner, movieKey, "adaptive-reserve")
	applied := recordTimeouts(h)
	h.m.PlaybackProgress(owner.ID, "adaptive-reserve", movieKey, reserveAt, "playing")
	c := <-e.calls
	if c.length != 8<<20 {
		t.Fatalf("adaptive reserve = %d bytes, want the 8 MiB cold budget", c.length)
	}
	// The planned timeout is logged before the request is made.
	if planned := log.lines("source reserve planned"); len(planned) != 1 || !strings.Contains(planned[0], " deadline=18s ") {
		t.Fatalf("adaptive reserve planned %q, want an 18 s deadline", planned)
	}
	// The logged timeout is the one the request runs under.
	if d := <-applied; d != 18*time.Second || c.deadline.IsZero() {
		t.Fatalf("adaptive reserve ran under a %v timeout (deadline %v), want 18 s", d, c.deadline)
	}
	if _, until, _ := reserveHeld(h, ps.ID); !nearDuration(until, reserveAt+time.Duration(float64(8<<20)/reserveBps*float64(time.Second))) {
		t.Fatalf("adaptive reserve until %v", until)
	}
	h.m.Stop(ps.ID)
}
