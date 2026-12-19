package playback

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A pause and a resume at the same position start a run with the same
// source and end as the one they cancelled. The cancelled run finishing
// late must not touch its replacement; the replacement's own end applies.
func TestReserveLateRunDoesNotTouchItsReplacement(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	e.replies = make(chan chan error, 4)
	ps := h.prepare(owner, movieKey, "late-run")
	h.m.PlaybackProgress(owner.ID, "late-run", movieKey, reserveAt, "playing")
	<-e.calls
	first := <-e.replies
	h.m.PlaybackProgress(owner.ID, "late-run", movieKey, reserveAt, "paused")
	h.m.PlaybackProgress(owner.ID, "late-run", movieKey, reserveAt, "playing")
	<-e.calls
	second := <-e.replies
	// Release any request still waiting if the test stops early.
	defer func() {
		for _, reply := range []chan error{first, second} {
			select {
			case reply <- context.Canceled:
			default:
			}
		}
	}()
	first <- errNotKept // the cancelled run ends after its replacement started
	waitActive(t, h, 1)
	if from, until, running := reserveHeld(h, ps.ID); !running || from != reserveAt || until != reserveAt+5*time.Minute {
		t.Fatalf("the late run changed its replacement: %v..%v running %v", from, until, running)
	}
	if reserveCapped(h, ps.ID) || reserveHold(h, ps.ID) != 0 {
		t.Fatalf("the late run capped (%v) or held (%v) its replacement", reserveCapped(h, ps.ID), reserveHold(h, ps.ID))
	}
	second <- errNotKept // the replacement's own refusal applies
	reserveIdle(t, h)
	if from, until, running := reserveHeld(h, ps.ID); running || until != from || !reserveCapped(h, ps.ID) {
		t.Fatalf("the replacement's refusal did not apply: %v..%v running %v capped %v", from, until, running, reserveCapped(h, ps.ID))
	}
	h.m.Stop(ps.ID)
}

// A window is reused only under the policy that built it: after a switch
// between direct play and an encoder, the next report plans as it would
// from an empty reserve.
func TestReservePolicySwitchPlansFromEmpty(t *testing.T) {
	const bps = 1_000_000 // a 256 MiB encoder window outlasts the refill
	var e *recordingReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", bps*7200, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 4096), finish: true}
		h.testEngine = durableReserveEngine{e}
	})
	ps := h.prepare(owner, movieKey, "policy-switch")
	g := h.m.lookup(ps.ID).current()
	tm, duration := g.timeMapSnapshot(), g.infoSnapshot().Duration
	floor, readAhead := h.m.swapLatency.target(), h.cfg.Cache.PlaybackReadAhead()

	h.m.PlaybackProgress(owner.ID, "policy-switch", movieKey, reserveAt, "playing")
	reserveIdle(t, h)
	drainCalls(e)
	if _, until, _ := reserveHeld(h, ps.ID); until != reserveAt+5*time.Minute {
		t.Fatalf("direct-play window until %v", until)
	}

	// Direct play to encoder: inside the direct-play window, the encoder
	// plans its own reserve.
	h.tr.addHLS(ps.ID)
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
	at := reserveAt + 10*time.Second
	h.m.PlaybackProgress(owner.ID, "policy-switch", movieKey, at, "playing")
	reserveIdle(t, h)
	lo, n, _ := legacyReservePlan(tm, duration, at, floor, readAhead, 0, 0, false, nil)
	if calls := drainCalls(e); len(calls) != 1 || calls[0].Offset != lo || calls[0].Length != n {
		t.Fatalf("encoder after direct play requested %+v, want %d bytes at %d", calls, n, lo)
	}
	// An HLS session keeps its own buffer figure: the encoder's finished
	// window is not added to it.
	if _, until, _ := reserveHeld(h, ps.ID); bufferedUntil(t, h, ps.ID) == until {
		t.Fatalf("an HLS session advertises the reserve window until %v", until)
	}

	// Encoder to direct play: inside the encoder window, direct play
	// starts its own confirmed run.
	h.tr.Stop(ps.ID)
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
	at += 10 * time.Second
	durable := e.durable.Load()
	h.m.PlaybackProgress(owner.ID, "policy-switch", movieKey, at, "playing")
	reserveIdle(t, h)
	if calls := drainCalls(e); len(calls) == 0 || e.durable.Load() == durable {
		t.Fatalf("direct play after an encoder requested %+v", calls)
	}
	if _, until, _ := reserveHeld(h, ps.ID); until != at+5*time.Minute {
		t.Fatalf("direct-play window after the switch until %v", until)
	}
	h.m.Stop(ps.ID)
}

// An encoder session keeps the previous gate exactly. With both workers
// busy its run is refused and the empty window is recorded at the
// playhead, as before; a seek just behind it then waits as before, and one
// further back plans.
func TestEncoderReserveWithBusyWorkersIsUnchanged(t *testing.T) {
	h, e := newReserveHarness(t, nil)
	ps := h.prepare(owner, movieKey, "busy-encoder")
	h.tr.addHLS(ps.ID)
	target := min(h.m.swapLatency.target(), h.cfg.Cache.PlaybackReadAhead())
	held := reserveAt
	// The previous gate for a window [held, held) recorded at a refused
	// start: a report waits from held-target while 30 s of it remain.
	waits := func(at time.Duration) bool { return at >= held-target && at < held && at+reserveRefill <= held }
	seek, back := held-40*time.Second, held-target-10*time.Second
	if !waits(seek) || waits(back) {
		t.Fatalf("handoff target %v does not exercise the gate", target)
	}
	h.m.mu.Lock()
	h.m.reserveActive = 2 // both workers busy
	h.m.mu.Unlock()
	h.m.PlaybackProgress(owner.ID, "busy-encoder", movieKey, held, "playing")
	if from, until, running := reserveHeld(h, ps.ID); running || from != held || until != held {
		t.Fatalf("a refused start left %v..%v running %v, want the empty window at %v", from, until, running, held)
	}
	h.m.mu.Lock()
	h.m.reserveActive = 0
	h.m.mu.Unlock()
	h.m.PlaybackProgress(owner.ID, "busy-encoder", movieKey, seek, "playing")
	// No run started (a started run would hold its window before its
	// request reaches the engine).
	if from, until, running := reserveHeld(h, ps.ID); running || from != held || until != held {
		t.Fatalf("a seek the previous gate held started a run: %v..%v running %v", from, until, running)
	}
	noReserveRequest(t, e, "a seek the previous gate held")
	h.m.PlaybackProgress(owner.ID, "busy-encoder", movieKey, back, "playing")
	if c := <-e.calls; c.Length != 256<<20 {
		t.Fatalf("encoder reserve after the seek = %d bytes", c.Length)
	}
	h.m.Stop(ps.ID)
}

// mixedReserveEngine confirms Usenet runs through the durable prefetch and
// opens the releases named in adaptive as playback-range sources.
type mixedReserveEngine struct {
	durableReserveEngine
	adaptive string
	acalls   chan adaptiveReserveCall
}

func (e mixedReserveEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	src, err := e.Engine.Open(ctx, id, nzb)
	if err != nil || id != e.adaptive {
		return src, err
	}
	return &adaptiveReserveSource{fakeSource: src.(*fakeSource), calls: e.acalls, finish: true}, nil
}

// The cap belongs to confirmable runs of the source and configuration it
// was set under: a failover or a new configuration plans in full, a source
// that cannot be confirmed is never capped, and any confirmed run clears
// it, a playback-range run included.
func TestReserveCapFollowsItsSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, h *harness, id string)
	}{
		{"failover to another Usenet copy", func(t *testing.T, h *harness, id string) {
			if _, err := h.m.Failover(t.Context(), id, reserveAt); err != nil {
				t.Fatal(err)
			}
		}},
		{"failover to an unconfirmable copy", func(t *testing.T, h *harness, id string) {
			h.resolver.candidates[1].Protocol = core.ProtocolHTTP
			if _, err := h.m.Failover(t.Context(), id, reserveAt); err != nil {
				t.Fatal(err)
			}
		}},
		{"new configuration", func(t *testing.T, h *harness, id string) {
			h.m.SetConfig(h.cfg)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *recordingReserveEngine
			h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour), mkv("B", reserveSize, 2*time.Hour)}, []string{"A", "B"}, func(h *harness, _ *Options) {
				e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 4096), finish: true, result: errNotKept}
				h.testEngine = durableReserveEngine{e}
			})
			log := captureReserveLog(h)
			ps := h.prepare(owner, movieKey, "cap-source")
			h.m.PlaybackProgress(owner.ID, "cap-source", movieKey, reserveAt, "playing")
			reserveIdle(t, h)
			if !reserveCapped(h, ps.ID) {
				t.Fatal("a refused run did not cap")
			}
			tc.change(t, h, ps.ID)
			e.mu.Lock()
			e.result = nil
			e.mu.Unlock()
			h.m.PlaybackProgress(owner.ID, "cap-source", movieKey, reserveAt+reserveRefill, "playing")
			reserveIdle(t, h)
			if got := plannedSizes(log); fmt.Sprint(got) != fmt.Sprint([]int64{largeReserve, largeReserve}) {
				t.Fatalf("planned sizes %v, want the full size after the change", got)
			}
			h.m.Stop(ps.ID)
		})
	}

	t.Run("confirmed playback-range run", func(t *testing.T) {
		var e *recordingReserveEngine
		var acalls chan adaptiveReserveCall
		h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour), mkv("B", reserveSize, 2*time.Hour)}, []string{"A", "B"}, func(h *harness, _ *Options) {
			e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 4096), finish: true, result: errNotKept}
			acalls = make(chan adaptiveReserveCall, 8)
			h.testEngine = mixedReserveEngine{durableReserveEngine: durableReserveEngine{e}, adaptive: "B", acalls: acalls}
		})
		ps := h.prepare(owner, movieKey, "cap-range")
		h.m.PlaybackProgress(owner.ID, "cap-range", movieKey, reserveAt, "playing")
		reserveIdle(t, h)
		if !reserveCapped(h, ps.ID) {
			t.Fatal("a refused run did not cap")
		}
		if _, err := h.m.Failover(t.Context(), ps.ID, reserveAt); err != nil {
			t.Fatal(err)
		}
		h.m.PlaybackProgress(owner.ID, "cap-range", movieKey, reserveAt+time.Second, "playing")
		<-acalls
		reserveIdle(t, h)
		// The playback-range run finished without error: it is confirmed
		// by the source, advertised, and clears the cap.
		_, until, _ := reserveHeld(h, ps.ID)
		if until <= reserveAt+time.Second || bufferedUntil(t, h, ps.ID) != until {
			t.Fatalf("confirmed playback-range run until %v advertised %v", until, bufferedUntil(t, h, ps.ID))
		}
		if reserveCapped(h, ps.ID) {
			t.Fatal("a confirmed run left the cap in place")
		}
		h.m.Stop(ps.ID)
	})
}

// A session's own run is cancelled before the cache limit is read for the
// next one, even with both workers busy.
func TestDirectPlaySeekCancelsItsRunBeforeReadingTheLimit(t *testing.T) {
	cache := &limitedCache{fakeCache: newFakeCache(), limit: -1}
	h, e := newDurableReserveHarness(t, cache)
	a := h.prepare(owner, movieKey, "seek-a")
	b := h.prepare(friend, movieKey, "seek-b")
	sa := h.m.lookup(a.ID)
	var mu sync.Mutex
	var seeking, readWhileRunning bool
	cache.onRead = func() {
		sa.reserve.mu.Lock()
		running := sa.reserve.running
		sa.reserve.mu.Unlock()
		mu.Lock()
		readWhileRunning = readWhileRunning || seeking && running
		mu.Unlock()
	}
	h.m.PlaybackProgress(owner.ID, "seek-a", movieKey, reserveAt, "playing")
	<-e.calls
	h.m.PlaybackProgress(friend.ID, "seek-b", movieKey, reserveAt, "playing")
	<-e.calls
	mu.Lock()
	seeking = true
	mu.Unlock()
	h.m.PlaybackProgress(owner.ID, "seek-a", movieKey, 100*time.Second, "playing")
	mu.Lock()
	bad := readWhileRunning
	mu.Unlock()
	if bad {
		t.Fatal("the cache limit was read while the session's own run was still running")
	}
	if _, _, running := reserveHeld(h, a.ID); running {
		// Either the seek found a free worker and started a new run, or
		// it found both busy and left none: never the old run.
		if from, _, _ := reserveHeld(h, a.ID); from != 100*time.Second {
			t.Fatal("the seek left the session's old run in place")
		}
	}
	h.m.Stop(a.ID)
	h.m.Stop(b.ID)
}

// Two reports for one session at once: only one reads the cache limit and
// starts a run. The claim is a flag taken under the reserve's lock before
// the limit is read.
func TestDirectPlayConcurrentReportsStartOneRun(t *testing.T) {
	cache := &limitedCache{fakeCache: newFakeCache(), limit: -1}
	h, e := newReserveHarness(t, cache)
	log := captureReserveLog(h)
	ps := h.prepare(owner, movieKey, "concurrent")
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool // only the first read blocks
	cache.onRead = func() {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	done := make(chan struct{})
	go func() {
		h.m.PlaybackProgress(owner.ID, "concurrent", movieKey, reserveAt, "playing")
		close(done)
	}()
	<-entered // the first report is reading the limit
	h.m.PlaybackProgress(owner.ID, "concurrent", movieKey, reserveAt, "playing")
	close(release)
	<-done
	<-e.calls
	noReserveRequest(t, e, "the second report")
	if n := cache.reads.Load(); n != 1 {
		t.Fatalf("the cache limit was read %d times, want once", n)
	}
	if planned := log.lines("source reserve planned"); len(planned) != 1 {
		t.Fatalf("%d runs planned, want one", len(planned))
	}
	h.m.Stop(ps.ID)
}

// A direct-play session whose refused run was rolled back holds nothing and
// does not take a share of the cache.
func TestDirectPlayShareIgnoresARolledBackReserve(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	e.finish, e.result = true, errNotKept
	b := h.prepare(friend, movieKey, "rolled-back-b")
	h.m.PlaybackProgress(friend.ID, "rolled-back-b", movieKey, reserveAt, "playing")
	reserveIdle(t, h)
	if from, until, running := reserveHeld(h, b.ID); running || until != from {
		t.Fatalf("refused reserve holds %v..%v", from, until)
	}
	a := h.prepare(owner, movieKey, "rolled-back-a")
	if n := h.m.directReserveHolders(h.m.lookup(a.ID)); n != 1 {
		t.Fatalf("holders = %d, want only the asking session", n)
	}
	h.m.Stop(a.ID)
	h.m.Stop(b.ID)
}

// The hold after an empty plan saturates like the other additions: a
// report at the largest position holds instead of wrapping.
func TestDirectPlayReserveHoldSaturates(t *testing.T) {
	h, e := newReserveHarness(t, nil)
	ps := h.prepare(owner, movieKey, "hold-saturates")
	pos := time.Duration(math.MaxInt64 - int64(time.Second))
	h.m.PlaybackProgress(owner.ID, "hold-saturates", movieKey, pos, "playing")
	noReserveRequest(t, e, "a report past the end")
	if hold := reserveHold(h, ps.ID); hold < pos {
		t.Fatalf("hold %v wrapped below the playhead %v", hold, pos)
	}
	h.m.Stop(ps.ID)
}

// A confirmed direct-play run keeps the 45 s deadline, and the logged
// timeout is the one it runs under.
func TestDirectPlayReserveRunsUnderItsLoggedTimeout(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	e.finish = true
	log := captureReserveLog(h)
	applied := recordTimeouts(h)
	ps := h.prepare(owner, movieKey, "timeout")
	h.m.PlaybackProgress(owner.ID, "timeout", movieKey, reserveAt, "playing")
	reserveIdle(t, h)
	if d := <-applied; d != 45*time.Second {
		t.Fatalf("run timeout %v, want 45 s", d)
	}
	if planned := log.lines("source reserve planned"); len(planned) != 1 || !strings.Contains(planned[0], " deadline=45s ") {
		t.Fatalf("planned %q, want the 45 s timeout logged", planned)
	}
	drainCalls(e)
	h.m.Stop(ps.ID)
}

// calledFrom reports whether the caller's stack passes through a function
// of this package with the given name.
func calledFrom(name string) bool {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "."+name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// A direct-play plan blocked in the policy lookup or on the cache limit
// yields to whatever happened to the session meanwhile, and so does one
// whose policy changes after its last lookup: no run, no hold, and another
// policy's run is neither cancelled nor replaced.
func TestDirectPlayPlanYieldsToChangesWhileItBlocks(t *testing.T) {
	report := func(state string) func(*testing.T, *harness, string) {
		return func(t *testing.T, h *harness, id string) {
			h.m.PlaybackProgress(owner.ID, "yield", movieKey, reserveAt, state)
		}
	}
	type change struct {
		name    string
		limit   int64 // 0: the plan comes out empty and would set a hold
		during  func(t *testing.T, h *harness, id string)
		late    bool // the change lands after the plan's last policy lookup
		encoder bool
	}
	changes := []change{
		{"pause", -1, report("paused"), false, false},
		{"pause before an empty plan", 0, report("paused"), false, false},
		{"buffering", -1, report("buffering"), false, false},
		{"stop", -1, func(t *testing.T, h *harness, id string) { h.m.Stop(id) }, false, false},
		{"config change", -1, func(t *testing.T, h *harness, id string) { h.m.SetConfig(h.cfg) }, false, false},
		{"failover", -1, func(t *testing.T, h *harness, id string) {
			if _, err := h.m.Failover(t.Context(), id, reserveAt); err != nil {
				t.Fatal(err)
			}
		}, false, false},
		{"switch to an encoder before its first report", -1, func(t *testing.T, h *harness, id string) {
			h.tr.addHLS(id)
		}, false, false},
		{"switch to an encoder", -1, func(t *testing.T, h *harness, id string) {
			h.tr.addHLS(id)
			report("playing")(t, h, id)
		}, false, true},
		{"policy change after the last lookup", -1, func(t *testing.T, h *harness, id string) {
			h.m.SetDecision(id, core.Decision{Kind: core.DecisionTranscode})
		}, true, false},
	}
	for _, point := range []string{"liveness lookup", "policy lookup", "limit read"} {
		for _, tc := range changes {
			t.Run(point+"/"+tc.name, func(t *testing.T) {
				cache := &limitedCache{fakeCache: newFakeCache(), limit: tc.limit}
				var e *recordingReserveEngine
				h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour), mkv("B", reserveSize, 2*time.Hour)}, []string{"A", "B"}, func(h *harness, _ *Options) {
					e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 8)}
					h.testEngine = e
					h.testCache = cache
				})
				ps := h.prepare(owner, movieKey, "yield")
				s := h.m.lookup(ps.ID)
				entered, release := make(chan struct{}), make(chan struct{})
				var armed, blocked, changed atomic.Bool
				barrier := func() {
					if armed.Load() && blocked.CompareAndSwap(false, true) {
						close(entered)
						<-release
					}
				}
				var lateChange func()
				lookup := h.m.deps.HLSLookup
				h.m.deps.HLSLookup = func(id string) (core.HLSSession, bool) {
					hls, ok := lookup(id)
					if point == "policy lookup" && calledFrom("reserveDirectPlay") ||
						point == "liveness lookup" && calledFrom("sessionCountsForLimit") && calledFrom("maintainReserve") {
						barrier() // the change lands after this answer
					}
					if tc.late && blocked.Load() && calledFrom("lockIfCurrent") && changed.CompareAndSwap(false, true) {
						lateChange()
					}
					return hls, ok
				}
				if point == "limit read" {
					cache.onRead = barrier
				}
				armed.Store(true)
				done := make(chan struct{})
				go func() {
					h.m.PlaybackProgress(owner.ID, "yield", movieKey, reserveAt, "playing")
					close(done)
				}()
				<-entered
				lateChange = func() { tc.during(t, h, ps.ID) }
				if !tc.late {
					tc.during(t, h, ps.ID)
				}
				if tc.encoder {
					if c := <-e.calls; c.Length != 256<<20 {
						t.Fatalf("encoder reserve = %d bytes", c.Length)
					}
				}
				s.reserve.mu.Lock()
				run := s.reserve.run
				s.reserve.mu.Unlock()
				close(release)
				<-done
				s.reserve.mu.Lock()
				after, direct, running, hold := s.reserve.run, s.reserve.direct, s.reserve.running, s.reserve.hold
				s.reserve.mu.Unlock()
				if tc.late && !changed.Load() {
					t.Fatal("the plan made no policy lookup after the barrier")
				}
				if after != run || direct || running != tc.encoder || hold != 0 {
					t.Fatalf("the stale plan acted: run %d -> %d, direct %v, running %v, hold %v", run, after, direct, running, hold)
				}
				noReserveRequest(t, e, "the stale plan")
				h.m.Stop(ps.ID)
			})
		}
	}
}

// A request still outstanding is kept on a seek by the previous code's rule
// applied to this reserve's own state: from the start of the window of the
// request the previous code would have made (its end less the previous
// target) up to the later of the run's own planned end and that window's
// end. A run planned past the previous window keeps its whole planned end,
// where the previous code, whose run ended with that window, started a new
// request; a run the cache share cut shorter than the previous request is
// still kept to the previous window's end, as the previous code kept its own
// request. A seek outside is a new request, its first slice the previous
// request from there, within the share. The edges come from the previous
// planner at each bitrate, with no share and with a share below, equal to
// and above the previous request.
func TestDirectPlayRunningRequestIsKeptAsBefore(t *testing.T) {
	for _, mbit := range []int64{5, 20, 40, 80} {
		bps := mbit * 1_000_000 / 8
		probe := newHarness(t, []*fakeRelease{mkv("A", bps*7200, 2*time.Hour)}, []string{"A"}, func(*harness, *Options) {})
		g := probe.m.lookup(probe.prepare(owner, movieKey, "edges").ID).current()
		tm, duration := g.timeMapSnapshot(), g.infoSnapshot().Duration
		floor, readAhead := probe.m.swapLatency.target(), probe.cfg.Cache.PlaybackReadAhead()
		_, prevN, until := legacyReservePlan(tm, duration, reserveAt, floor, readAhead, 0, 0, false, nil)
		from := until - min(floor, readAhead)
		for _, share := range []struct {
			name  string
			bytes int64 // the cache share of one viewer; 0 is no share
		}{{"no share", 0}, {"share below the previous request", prevN * 2 / 3}, {"share equal to the previous request", prevN}, {"share above the previous request", prevN * 3 / 2}} {
			for _, tc := range []struct {
				name string
				at   func(planEnd time.Duration) time.Duration
			}{
				{"just before the previous window", func(time.Duration) time.Duration { return from - time.Millisecond }},
				{"at the previous window's start", func(time.Duration) time.Duration { return from }},
				{"back 10 s", func(time.Duration) time.Duration { return reserveAt - 10*time.Second }},
				{"just before the previous window's end", func(time.Duration) time.Duration { return until - time.Millisecond }},
				{"at the previous window's end", func(time.Duration) time.Duration { return until }},
				{"just before the planned end", func(end time.Duration) time.Duration { return end - time.Millisecond }},
				{"at the planned end", func(end time.Duration) time.Duration { return end }},
				{"midway between the planned end and the previous end", func(end time.Duration) time.Duration { return min(end, until) + (max(end, until)-min(end, until))/2 }},
			} {
				t.Run(fmt.Sprintf("%d Mbit/s %s %s", mbit, share.name, tc.name), func(t *testing.T) {
					var e *recordingReserveEngine
					h := newHarness(t, []*fakeRelease{mkv("A", bps*7200, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
						e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 8), replies: make(chan chan error, 8)}
						h.testEngine = durableReserveEngine{e}
						if share.bytes > 0 {
							h.testCache = &limitedCache{fakeCache: newFakeCache(), limit: share.bytes * reserveCacheShare}
						}
					})
					// The first slice of a run is the previous request within
					// the share.
					within := func(n int64) int64 {
						if share.bytes > 0 {
							return min(n, share.bytes)
						}
						return n
					}
					defer releaseRuns(h, e)
					ps := h.prepare(owner, movieKey, "keep")
					h.m.PlaybackProgress(owner.ID, "keep", movieKey, reserveAt, "playing")
					c := <-e.calls
					first := <-e.replies
					defer func() { first <- context.Canceled }()
					if c.Length != within(prevN) {
						t.Fatalf("first request %d bytes, want the previous request %d within the share %d", c.Length, prevN, share.bytes)
					}
					_, planEnd, _ := reserveHeld(h, ps.ID)
					at := tc.at(planEnd)
					kept := at >= from && at < max(planEnd, until)
					if at >= duration || planEnd <= reserveAt {
						t.Fatalf("seek to %v, planned end %v, previous end %v", at, planEnd, until)
					}
					// The rows must reach the band they name.
					if (share.bytes == 0 || share.bytes > prevN) && planEnd <= until || share.bytes > 0 && share.bytes < prevN && planEnd >= until {
						t.Fatalf("planned end %v, previous end %v: not the case this row is for", planEnd, until)
					}
					s := h.m.lookup(ps.ID)
					s.reserve.mu.Lock()
					run := s.reserve.run
					s.reserve.mu.Unlock()
					h.m.PlaybackProgress(owner.ID, "keep", movieKey, at, "playing")
					s.reserve.mu.Lock()
					after, running := s.reserve.run, s.reserve.running
					s.reserve.mu.Unlock()
					if !running || (after == run) != kept {
						t.Fatalf("seek to %v (previous window %v..%v, planned end %v): run %d -> %d running %v, want kept %v", at, from, until, planEnd, run, after, running, kept)
					}
					if kept {
						noReserveRequest(t, e, "a seek that keeps the request")
						return
					}
					_, want, _ := legacyReservePlan(tm, duration, at, floor, readAhead, 0, 0, false, nil)
					c = <-e.calls
					(<-e.replies) <- context.Canceled
					if c.Length != within(want) {
						t.Fatalf("new request %d bytes, want the previous request from %v, %d, within the share %d", c.Length, at, want, share.bytes)
					}
					h.m.Stop(ps.ID)
				})
			}
		}
	}
}

// At 20 Mbit/s with a 150 MB cache share, a run from 600 s plans less than
// the previous request (about 237.5 MB, to 690 s) and ends near 660 s. A
// seek to 670 s while it is outstanding keeps it, as the previous code kept
// its own request, instead of asking for a second 150 MB.
func TestDirectPlayRequestCutByTheShareIsKeptAsBefore(t *testing.T) {
	const bps, share = 20_000_000 / 8, int64(150_000_000)
	var e *recordingReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", bps*7200, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 8), replies: make(chan chan error, 8)}
		h.testEngine = durableReserveEngine{e}
		h.testCache = &limitedCache{fakeCache: newFakeCache(), limit: share * reserveCacheShare}
	})
	defer releaseRuns(h, e)
	ps := h.prepare(owner, movieKey, "share-keep")
	g := h.m.lookup(ps.ID).current()
	_, prevN, prevUntil := legacyReservePlan(g.timeMapSnapshot(), g.infoSnapshot().Duration, reserveAt, h.m.swapLatency.target(), h.cfg.Cache.PlaybackReadAhead(), 0, 0, false, nil)
	h.m.PlaybackProgress(owner.ID, "share-keep", movieKey, reserveAt, "playing")
	c := <-e.calls
	first := <-e.replies
	defer func() { first <- context.Canceled }()
	if c.Length != share || prevN <= share {
		t.Fatalf("first request %d bytes, want the share %d below the previous request %d", c.Length, share, prevN)
	}
	at := 670 * time.Second
	if _, planEnd, _ := reserveHeld(h, ps.ID); planEnd >= at || prevUntil <= at {
		t.Fatalf("planned end %v, previous end %v: the seek to %v is not between them", planEnd, prevUntil, at)
	}
	s := h.m.lookup(ps.ID)
	s.reserve.mu.Lock()
	run := s.reserve.run
	s.reserve.mu.Unlock()
	h.m.PlaybackProgress(owner.ID, "share-keep", movieKey, at, "playing")
	s.reserve.mu.Lock()
	after, running := s.reserve.run, s.reserve.running
	s.reserve.mu.Unlock()
	if !running || after != run {
		t.Fatalf("the seek to %v replaced the outstanding request: run %d -> %d running %v", at, run, after, running)
	}
	noReserveRequest(t, e, "a seek inside the previous request")
	h.m.Stop(ps.ID)
}

// releaseRuns answers every request still waiting for its reply until no
// run holds a worker, so a failed check ends the test instead of leaving a
// run that its cleanup waits for. The loop is bounded by count, not by time.
func releaseRuns(h *harness, e *recordingReserveEngine) {
	for range 10_000_000 {
		select {
		case reply := <-e.replies:
			reply <- context.Canceled
			continue
		default:
		}
		h.m.mu.Lock()
		active := h.m.reserveActive
		h.m.mu.Unlock()
		if active == 0 {
			return
		}
		runtime.Gosched()
	}
}

// A delivery-reporting source keeps the previous keep rule: its running run
// is kept only up to its own planned end, never to the end of the request
// the previous sizing would have made without its budget. A report 1 s past
// that end replaces it.
func TestDirectPlayAdaptiveRunIsKeptOnlyToItsOwnEnd(t *testing.T) {
	var e *adaptiveReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &adaptiveReserveEngine{Engine: h.engine, calls: make(chan adaptiveReserveCall, 8)}
		h.testEngine = e
	})
	ps := h.prepare(owner, movieKey, "adaptive-keep")
	h.m.PlaybackProgress(owner.ID, "adaptive-keep", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.length != 8<<20 {
		t.Fatalf("adaptive reserve = %d bytes, want the 8 MiB cold budget", c.length)
	}
	_, until, _ := reserveHeld(h, ps.ID)
	at := until + time.Second
	if at >= reserveAt+playableReserve {
		t.Fatalf("report at %v is not inside the previous unbudgeted window", at)
	}
	s := h.m.lookup(ps.ID)
	s.reserve.mu.Lock()
	run := s.reserve.run
	s.reserve.mu.Unlock()
	h.m.PlaybackProgress(owner.ID, "adaptive-keep", movieKey, at, "playing")
	s.reserve.mu.Lock()
	after, running, from := s.reserve.run, s.reserve.running, s.reserve.from
	s.reserve.mu.Unlock()
	if after == run || !running || from != at {
		t.Fatalf("a report past the adaptive run's end (%v) kept it: run %d -> %d running %v from %v", until, run, after, running, from)
	}
	<-e.calls
	h.m.Stop(ps.ID)
}

// Against a cache that keeps nothing the reserve requests no more than the
// previous sizing: at 5, 20, 40 and 80 Mbit/s, on a fast link (each request
// answered by the next second) and on a slow one (a request takes its size
// over 4 MB/s, at most the 45 s deadline), over five minutes of once-a-second
// reports, without seeks and with seeks where both rules are in the same
// state: a jump outside any window, where both start the same request, then
// at once a seek back or forward while that request is outstanding; each with
// no cache share and with a share below, equal to and above the previous
// request (the previous code had no share). The previous rule is replayed on
// the same reports with its own planner and gate under the same model: a refused write reported
// success, a request past the deadline rolled back, and a new request
// cancelled the running one. (After a refusal the 30 s hold can put the next
// attempt later than the previous code's, so a seek made then may be decided
// differently, though by the same rule; those are not generated here.)
func TestDirectPlayReserveCostsNoMoreThanBeforeAtAnyBitrate(t *testing.T) {
	// Every 50 s: a jump outside any window, then at once a seek back or
	// forward from it, which keeps or replaces the outstanding request by
	// the same rule on both sides. The first request, at clock 0, gets a
	// seek too.
	jumps := []time.Duration{0, -150 * time.Second, 300 * time.Second, -120 * time.Second, 200 * time.Second, -100 * time.Second}
	inside := []time.Duration{-10 * time.Second, 10 * time.Second, -5 * time.Second, 5 * time.Second, -20 * time.Second, 15 * time.Second}
	for _, mbit := range []int64{5, 20, 40, 80} {
		bps := mbit * 1_000_000 / 8
		probe := newHarness(t, []*fakeRelease{mkv("A", bps*7200, 2*time.Hour)}, []string{"A"}, func(*harness, *Options) {})
		pg := probe.m.lookup(probe.prepare(owner, movieKey, "share").ID).current()
		_, prevN, _ := legacyReservePlan(pg.timeMapSnapshot(), pg.infoSnapshot().Duration, 600*time.Second, probe.m.swapLatency.target(), probe.cfg.Cache.PlaybackReadAhead(), 0, 0, false, nil)
		for _, link := range []struct {
			name string
			rate float64 // bytes per second; 0 answers by the next second
		}{{"fast link", 0}, {"slow link", 4e6}} {
			for _, seeking := range []bool{false, true} {
				for _, share := range []struct {
					name  string
					bytes int64 // the cache share of one viewer; 0 is no share
				}{{"", 0}, {" share below the previous request", prevN * 2 / 3}, {" share equal to the previous request", prevN}, {" share above the previous request", prevN * 3 / 2}} {
					name := fmt.Sprintf("%d Mbit/s %s", mbit, link.name)
					if seeking {
						name += " with seeks"
					}
					name += share.name
					t.Run(name, func(t *testing.T) {
						var e *recordingReserveEngine
						h := newHarness(t, []*fakeRelease{mkv("A", bps*7200, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
							e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 64), replies: make(chan chan error, 64)}
							h.testEngine = durableReserveEngine{e}
							if share.bytes > 0 {
								h.testCache = &limitedCache{fakeCache: newFakeCache(), limit: share.bytes * reserveCacheShare}
							}
						})
						h.m.reserveTimeout = expiringTimeout
						ps := h.prepare(owner, movieKey, "cost")
						s := h.m.lookup(ps.ID)
						g := s.current()
						tm, duration := g.timeMapSnapshot(), g.infoSnapshot().Duration
						floor, readAhead := h.m.swapLatency.target(), h.cfg.Cache.PlaybackReadAhead()
						const timeout = 45 * time.Second
						ends := func(n int64, at time.Duration) (time.Duration, bool) {
							if link.rate == 0 {
								return at, false
							}
							took := time.Duration(float64(n) / link.rate * float64(time.Second))
							return at + min(took, timeout), took > timeout
						}

						// The reports, each at a clock second and a playhead; a
						// seek is a second report at the same clock.
						type report struct{ clock, pos time.Duration }
						var reports []report
						type pending struct {
							reply           chan error
							started, doneAt time.Duration
							err             error
							token           uint64
						}
						var waiting []pending
						defer func() {
							for _, w := range waiting {
								w.reply <- context.Canceled
							}
						}()
						var got int64
						var token uint64
						send := func(r report) bool {
							s.reserve.mu.Lock()
							current := s.reserve.run
							s.reserve.mu.Unlock()
							keep := waiting[:0]
							for _, w := range waiting {
								switch {
								case w.token != current:
									w.reply <- context.Canceled // a cancelled run stops at once
								case w.doneAt <= r.clock && r.clock > w.started:
									w.reply <- w.err
								default:
									keep = append(keep, w)
								}
							}
							waiting = keep
							waitActive(t, h, len(waiting))
							reports = append(reports, r)
							h.m.PlaybackProgress(owner.ID, "cost", movieKey, r.pos, "playing")
							s.reserve.mu.Lock()
							run, running := s.reserve.run, s.reserve.running
							s.reserve.mu.Unlock()
							if running && run != token {
								token = run
								c := <-e.calls
								reply := <-e.replies
								doneAt, late := ends(c.Length, r.clock)
								err := errNotKept
								if late {
									err = errExpire
								}
								waiting = append(waiting, pending{reply, r.clock, doneAt, err, run})
								got += c.Length
								return true
							}
							return false
						}
						pos := 600 * time.Second
						for clock := time.Duration(0); clock < 300*time.Second; clock += time.Second {
							i := int(clock / (50 * time.Second))
							if seeking && clock%(50*time.Second) == 0 && i < len(jumps) {
								pos += jumps[i]
								if !send(report{clock, pos}) {
									t.Fatalf("the jump to %v at %v started no request", pos, clock)
								}
								pos += inside[i]
								send(report{clock, pos})
							} else {
								send(report{clock, pos})
							}
							pos += time.Second
						}

						var want int64
						var until, startPos, startClock, doneAt time.Duration
						var has, running, ok bool
						target := min(floor, readAhead)
						for _, r := range reports {
							if running && r.clock >= doneAt && r.clock > startClock {
								running = false
								if !ok {
									until = startPos
								}
							}
							if has && r.pos >= until-target && r.pos < until && (running || r.pos+reserveRefill <= until) {
								continue
							}
							_, n, u := legacyReservePlan(tm, duration, r.pos, floor, readAhead, 0, 0, false, nil)
							if n <= 0 || u <= r.pos {
								continue
							}
							want += n
							has, until, startPos, startClock, running = true, u, r.pos, r.clock, true
							var late bool
							doneAt, late = ends(n, r.clock)
							ok = !late
						}
						t.Logf("requested %d bytes, the previous rule %d", got, want)
						if got <= 0 || got > want {
							t.Fatalf("requested %d bytes in five minutes, the previous rule %d", got, want)
						}
						h.m.Stop(ps.ID)
					})
				}
			}
		}
	}
}

// After an attempt that kept nothing, the next one is gated as the previous
// code gated the window of the request it would have made: here (80 Mbit/s)
// that request ends at about 626.8 s and the gate waits from 90 s before its
// end while 30 s of it remain, so a seek back to 590 s waits and one to
// 597 s plans.
func TestDirectPlayReserveRefusalGateIsThePreviousGate(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	e.finish, e.result = true, errNotKept
	ps := h.prepare(owner, movieKey, "refusal-gate")
	h.m.PlaybackProgress(owner.ID, "refusal-gate", movieKey, reserveAt, "playing")
	reserveIdle(t, h)
	if calls := drainCalls(e); len(calls) != 1 || calls[0].Length != legacyReserveBytes {
		t.Fatalf("first attempt %+v, want the previous 256 MiB request", calls)
	}
	h.m.PlaybackProgress(owner.ID, "refusal-gate", movieKey, 590*time.Second, "playing")
	reserveIdle(t, h)
	if calls := drainCalls(e); len(calls) != 0 {
		t.Fatalf("a seek the previous gate held requested %+v", calls)
	}
	h.m.PlaybackProgress(owner.ID, "refusal-gate", movieKey, 597*time.Second, "playing")
	reserveIdle(t, h)
	if calls := drainCalls(e); len(calls) != 1 {
		t.Fatalf("a seek past the previous gate requested %+v, want one request", calls)
	}
	h.m.Stop(ps.ID)
}
