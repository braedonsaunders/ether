package playback

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func bufferedUntil(t *testing.T, h *harness, id string) time.Duration {
	t.Helper()
	for _, ps := range h.m.Sessions() {
		if ps.ID == id {
			return ps.BufferedUntil
		}
	}
	t.Fatalf("session %s not listed", id)
	return 0
}

// errNotKept is the durable prefetch's answer when a segment is not on disk
// afterwards (refused by a full cache, or evicted).
var errNotKept = errors.New("preload segment was not retained on disk")

var largeReserve = int64(reserveWarm + 300*reserveBps + reserveTail)

// replayReserve sends one report a second from..to and returns the requests
// each report led to, keyed by position.
func replayReserve(t *testing.T, h *harness, e *recordingReserveEngine, client string, from, to time.Duration) map[time.Duration][]prefetchCall {
	t.Helper()
	got := map[time.Duration][]prefetchCall{}
	for pos := from; pos <= to; pos += time.Second {
		h.m.PlaybackProgress(owner.ID, client, movieKey, pos, "playing")
		reserveIdle(t, h)
		if calls := drainCalls(e); len(calls) > 0 {
			got[pos] = calls
		}
	}
	return got
}

func reserveCapped(h *harness, id string) bool {
	s := h.m.lookup(id)
	s.reserve.mu.Lock()
	defer s.reserve.mu.Unlock()
	return s.reserve.capped
}

func reserveHold(h *harness, id string) time.Duration {
	s := h.m.lookup(id)
	s.reserve.mu.Lock()
	defer s.reserve.mu.Unlock()
	return s.reserve.hold
}

// A direct-play Usenet run is confirmed through the engine's durable
// prefetch one slice (the previous 256 MiB run size) at a time. A run whose
// first slice is not kept is rolled back and never advertised; a cache that
// stays full gets one attempt per refill interval of playback, each costing
// one slice, and after the first the plan itself is capped at 256 MiB.
func TestDirectPlayReserveNotKeptIsNotAdvertised(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	e.finish, e.result = true, errNotKept
	log := captureReserveLog(h)
	ps := h.prepare(owner, movieKey, "refused-reserve")
	var attempts []string
	for pos := reserveAt; pos <= reserveAt+time.Minute; pos += time.Second {
		h.m.PlaybackProgress(owner.ID, "refused-reserve", movieKey, pos, "playing")
		reserveIdle(t, h)
		for _, c := range drainCalls(e) {
			attempts = append(attempts, fmt.Sprintf("%v:%d", pos, c.Length))
		}
		if from, until, running := reserveHeld(h, ps.ID); running || until > from {
			t.Fatalf("at %v a refused reserve holds %v..%v", pos, from, until)
		}
		if b := bufferedUntil(t, h, ps.ID); b > pos {
			t.Fatalf("at %v a refused reserve is advertised until %v", pos, b)
		}
	}
	slice := fmt.Sprint(int64(legacyReserveBytes))
	want := []string{fmt.Sprintf("%v:%s", reserveAt, slice), fmt.Sprintf("%v:%s", reserveAt+reserveRefill, slice), fmt.Sprintf("%v:%s", reserveAt+2*reserveRefill, slice)}
	if fmt.Sprint(attempts) != fmt.Sprint(want) {
		t.Fatalf("requests %v, want one slice per refill interval: %v", attempts, want)
	}
	if got := plannedSizes(log); fmt.Sprint(got) != fmt.Sprint([]int64{largeReserve, legacyReserveBytes, legacyReserveBytes}) {
		t.Fatalf("planned sizes %v, want full then capped", got)
	}
	if e.durable.Load() != 3 || e.plain.Load() != 0 {
		t.Fatalf("durable %d plain %d requests, want every request durable", e.durable.Load(), e.plain.Load())
	}
	lines := log.lines("source reserve not stored")
	if len(lines) != 3 || !strings.Contains(lines[0], fmt.Sprintf("plannedBytes=%d ", largeReserve)) || !strings.Contains(lines[0], `reason="not retained"`) {
		t.Fatalf("refusals logged %q, want one per attempt with the planned bytes and a reason", lines)
	}
	if strings.Contains(strings.Join(lines, ""), errNotKept.Error()) {
		t.Fatal("the raw error text was logged")
	}
	h.m.Stop(ps.ID)
}

// The cap follows the last confirming run: not kept, not kept, kept, next
// plans large, capped, capped, large.
func TestDirectPlayReserveCapEndsWithAKeptRun(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	e.finish, e.results = true, []error{errNotKept, errNotKept, nil}
	log := captureReserveLog(h)
	h.prepare(owner, movieKey, "cap-reserve")
	replayReserve(t, h, e, "cap-reserve", reserveAt, reserveAt+61*time.Second)
	// The kept 256 MiB run (about 27 s) is under the 30 s refill, so the
	// next report starts the next run, at full size again.
	if got := plannedSizes(log); fmt.Sprint(got) != fmt.Sprint([]int64{largeReserve, legacyReserveBytes, legacyReserveBytes, largeReserve}) {
		t.Fatalf("planned sizes %v, want large, capped, capped, large", got)
	}
}

// A run is confirmed slice by slice, each slice at most the previous run
// size, contiguous from the run's start to its planned end. What was
// confirmed before a slice is not kept stays advertised, the rest is rolled
// back, and the failure holds and caps. A deadline after a confirmed slice
// keeps what was confirmed and is not a refusal; a deadline before any is.
func TestDirectPlayReserveKeepsConfirmedSlices(t *testing.T) {
	slices := int((largeReserve + legacyReserveBytes - 1) / legacyReserveBytes)
	for _, tc := range []struct {
		name    string
		results []error
		calls   int
		kept    int64 // slices kept; -1 = all
		refused bool
		reason  string // logged for a refusal
	}{
		{"all kept", nil, slices, -1, false, ""},
		{"not kept after two slices", []error{nil, nil, errNotKept}, 3, 2, true, `"not retained"`},
		{"refused by a full cache", []error{fmt.Errorf("store: %w", segcache.ErrPoolFull)}, 1, 0, true, "refused"},
		{"other error after one slice", []error{nil, errors.New("article missing")}, 2, 1, true, "other"},
		{"deadline after one slice", []error{nil, errExpire}, 2, 1, false, ""},
		{"deadline between two slices", []error{errKeptThenExpire}, 1, 1, false, ""},
		{"deadline before any", []error{errExpire}, 1, 0, true, "deadline"},
		// Only the run's own context is a cancellation or a deadline.
		{"inner cancellation", []error{fmt.Errorf("fetch: %w", context.Canceled)}, 1, 0, true, "other"},
		{"inner deadline after one slice", []error{nil, fmt.Errorf("fetch: %w", context.DeadlineExceeded)}, 2, 1, true, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := newDurableReserveHarness(t, nil)
			h.m.reserveTimeout = expiringTimeout
			e.finish, e.results = true, tc.results
			log := captureReserveLog(h)
			ps := h.prepare(owner, movieKey, "slices")
			h.m.PlaybackProgress(owner.ID, "slices", movieKey, reserveAt, "playing")
			reserveIdle(t, h)
			calls := drainCalls(e)
			if len(calls) != tc.calls {
				t.Fatalf("%d slice requests, want %d", len(calls), tc.calls)
			}
			var sum int64
			for i, c := range calls {
				want := min(int64(legacyReserveBytes), largeReserve-sum)
				if c.Length != want || c.Offset != calls[0].Offset+sum {
					t.Fatalf("slice %d = %+v, want %d bytes at %d", i, c, want, calls[0].Offset+sum)
				}
				sum += c.Length
			}
			want := reserveAt
			switch {
			case tc.kept < 0:
				want = reserveAt + 5*time.Minute
				if sum != largeReserve {
					t.Fatalf("slices cover %d bytes, want the planned %d", sum, largeReserve)
				}
			case tc.kept > 0:
				want = reserveUntil(tc.kept * legacyReserveBytes)
			}
			if _, until, _ := reserveHeld(h, ps.ID); !nearDuration(until, want) {
				t.Fatalf("reserve holds until %v, want %v", until, want)
			}
			if b := bufferedUntil(t, h, ps.ID); tc.kept != 0 && !nearDuration(b, want) || tc.kept == 0 && b > reserveAt {
				t.Fatalf("advertised until %v, want %v", b, want)
			}
			lines := log.lines("source reserve not stored")
			if tc.refused != (len(lines) == 1) || tc.refused != reserveCapped(h, ps.ID) || tc.refused != (reserveHold(h, ps.ID) == reserveAt+reserveRefill) {
				t.Fatalf("refused %v: logged %q, capped %v, hold %v", tc.refused, lines, reserveCapped(h, ps.ID), reserveHold(h, ps.ID))
			}
			if tc.refused && !strings.Contains(lines[0], " reason="+tc.reason) {
				t.Fatalf("refusal logged %q, want reason %s", lines[0], tc.reason)
			}
			for _, raw := range []string{"article missing", "store:", "fetch:"} {
				if strings.Contains(strings.Join(lines, ""), raw) {
					t.Fatal("the raw error text was logged")
				}
			}
			h.m.Stop(ps.ID)
		})
	}
}

// Against a cache that refuses every write for five minutes of once-a-second
// reports, the reserve asks for no more than the previous sizing did, on a
// fast link (each slice refused at once) and on a slow one (each run ends
// at its deadline before a slice is confirmed). Before, a refused write was
// invisible: every run reported success with a 256 MiB lead (about 27 s
// here, under the 30 s refill), so each report could start a new 256 MiB
// request.
func TestDirectPlayReserveFullCacheCostsNoMoreThanBefore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result error
	}{{"fast link", errNotKept}, {"slow link", errExpire}} {
		t.Run(tc.name, func(t *testing.T) {
			h, e := newDurableReserveHarness(t, nil)
			h.m.reserveTimeout = expiringTimeout
			e.finish, e.result = true, tc.result
			h.prepare(owner, movieKey, "full-reserve")
			got := replayReserve(t, h, e, "full-reserve", reserveAt, reserveAt+5*time.Minute-time.Second)
			var total int64
			var requests int
			for _, calls := range got {
				for _, c := range calls {
					total += c.Length
					requests++
				}
			}
			before := int64(300) * legacyReserveBytes
			if want := 10 * int64(legacyReserveBytes); total != want || requests != 10 || total > before {
				t.Fatalf("five minutes against a full cache requested %d bytes in %d requests, want %d and at most the previous %d", total, requests, want, before)
			}
		})
	}
}

// A source the engine cannot confirm keeps the unconfirmed prefetch, and its
// window is not advertised beyond what the source itself reports.
func TestDirectPlayUnconfirmedReserveIsNotAdvertised(t *testing.T) {
	var e *recordingReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 8), finish: true}
		h.testEngine = e // no durable prefetch
	})
	ps := h.prepare(owner, movieKey, "plain-reserve")
	h.m.PlaybackProgress(owner.ID, "plain-reserve", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != largeReserve {
		t.Fatalf("unconfirmed reserve = %d bytes", c.Length)
	}
	reserveIdle(t, h)
	if _, until, _ := reserveHeld(h, ps.ID); until != reserveAt+5*time.Minute {
		t.Fatalf("unconfirmed reserve holds until %v", until)
	}
	if b := bufferedUntil(t, h, ps.ID); b >= reserveAt+5*time.Minute {
		t.Fatalf("unconfirmed reserve advertised until %v", b)
	}
	if e.plain.Load() != 1 {
		t.Fatalf("plain requests %d", e.plain.Load())
	}
}

func TestReserveConfirmableOnlyForUsenet(t *testing.T) {
	nzb := []byte("<nzb/>")
	for _, tc := range []struct {
		name    string
		rel     core.Release
		payload []byte
		want    bool
	}{
		{"usenet", core.Release{}, nzb, true},
		{"local file", core.Release{}, []byte(localPayloadMagic + `{"localRef":"x"}`), false},
		{"no payload", core.Release{}, nil, false},
		{"torrent", core.Release{Protocol: core.ProtocolTorrent}, nzb, false},
		{"stream link", core.Release{Protocol: core.ProtocolHTTP}, nzb, false},
	} {
		if got := reserveConfirmable(tc.rel, tc.payload); got != tc.want {
			t.Errorf("%s: confirmable %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The window is advertised only while it holds the playhead, for the
// current source and the policy that built it.
func TestReserveWindowIsAdvertisedOnlyWhereItHolds(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	e.finish = true
	ps := h.prepare(owner, movieKey, "held-reserve")
	h.m.PlaybackProgress(owner.ID, "held-reserve", movieKey, reserveAt, "playing")
	<-e.calls
	reserveIdle(t, h)
	held := reserveAt + 5*time.Minute
	if b := bufferedUntil(t, h, ps.ID); b != held {
		t.Fatalf("finished reserve advertised until %v, want %v", b, held)
	}
	// A backward seek the reserve did not act on (reported while
	// buffering) leaves the playhead outside the window.
	h.m.PlaybackProgress(owner.ID, "held-reserve", movieKey, 2*time.Minute, "buffering")
	if b := bufferedUntil(t, h, ps.ID); b == held {
		t.Fatal("a window ahead of a backward seek is still advertised")
	}
	h.m.PlaybackProgress(owner.ID, "held-reserve", movieKey, reserveAt+10*time.Second, "buffering")
	if b := bufferedUntil(t, h, ps.ID); b != held {
		t.Fatalf("back inside the window it is advertised until %v, want %v", b, held)
	}
	// A switch to transcoding stops the direct-play window counting.
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
	if b := bufferedUntil(t, h, ps.ID); b == held {
		t.Fatal("a direct-play window is advertised for a transcoding session")
	}
	h.m.Stop(ps.ID)
}

// A failover to another copy stops advertising the old copy's window and
// stops it counting toward the cache share.
func TestReserveWindowEndsWithItsSource(t *testing.T) {
	var e *recordingReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour), mkv("B", reserveSize, 2*time.Hour)}, []string{"A", "B"}, func(h *harness, _ *Options) {
		e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 4096), finish: true}
		h.testEngine = durableReserveEngine{e}
	})
	ps := h.prepare(owner, movieKey, "swap-reserve")
	h.m.PlaybackProgress(owner.ID, "swap-reserve", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.ReleaseID != "A" {
		t.Fatalf("reserve on %q", c.ReleaseID)
	}
	reserveIdle(t, h)
	if b := bufferedUntil(t, h, ps.ID); b != reserveAt+5*time.Minute {
		t.Fatalf("finished reserve advertised until %v", b)
	}
	if _, err := h.m.Failover(t.Context(), ps.ID, reserveAt); err != nil {
		t.Fatal(err)
	}
	if b := bufferedUntil(t, h, ps.ID); b >= reserveAt+5*time.Minute {
		t.Fatalf("the old copy's window is advertised until %v after a failover", b)
	}
	other := h.prepare(friend, movieKey, "swap-other")
	if n := h.m.directReserveHolders(h.m.lookup(other.ID)); n != 1 {
		t.Fatalf("holders after the failover = %d, want only the asking session", n)
	}
	h.m.Stop(ps.ID)
	h.m.Stop(other.ID)
}

// A session that no longer plays directly does not take a share.
func TestDirectPlayShareIgnoresSessionsNoLongerDirect(t *testing.T) {
	h, e := newReserveHarness(t, &limitedCache{fakeCache: newFakeCache(), limit: 2_400_000_000})
	e.finish = true
	first := h.prepare(owner, movieKey, "share-gone-a")
	h.m.PlaybackProgress(owner.ID, "share-gone-a", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 600_000_000 {
		t.Fatalf("first reserve = %d bytes", c.Length)
	}
	reserveIdle(t, h)
	h.m.SetDecision(first.ID, core.Decision{Kind: core.DecisionTranscode})
	second := h.prepare(friend, movieKey, "share-gone-b")
	h.m.PlaybackProgress(friend.ID, "share-gone-b", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 600_000_000 {
		t.Fatalf("second reserve = %d bytes, want the whole quarter", c.Length)
	}
	h.m.Stop(first.ID)
	h.m.Stop(second.ID)
}

// Reports while a run is in flight in its window read nothing from the
// cache: the limit is read only to start a run.
func TestReserveReadsTheCacheLimitOnlyToStartARun(t *testing.T) {
	cache := &limitedCache{fakeCache: newFakeCache(), limit: 1_200_000_000}
	h, e := newReserveHarness(t, cache)
	ps := h.prepare(owner, movieKey, "limit-reads")
	h.m.PlaybackProgress(owner.ID, "limit-reads", movieKey, reserveAt, "playing")
	<-e.calls
	reads := cache.reads.Load()
	if reads != 1 {
		t.Fatalf("starting a run read the limit %d times", reads)
	}
	for i := 1; i <= 10; i++ {
		h.m.PlaybackProgress(owner.ID, "limit-reads", movieKey, reserveAt+time.Duration(i)*time.Second, "playing")
	}
	noReserveRequest(t, e, "reports during a run")
	if got := cache.reads.Load(); got != reads {
		t.Fatalf("reports during a run read the limit %d more times", got-reads)
	}
	h.m.Stop(ps.ID)
	reserveIdle(t, h)

	// With both reserve workers busy a report reads nothing either.
	waiting := h.prepare(friend, movieKey, "limit-busy")
	h.m.mu.Lock()
	h.m.reserveActive = 2
	h.m.mu.Unlock()
	reads = cache.reads.Load()
	for i := range 10 {
		h.m.PlaybackProgress(friend.ID, "limit-busy", movieKey, reserveAt+time.Duration(i)*time.Second, "playing")
	}
	h.m.mu.Lock()
	h.m.reserveActive = 0
	h.m.mu.Unlock()
	noReserveRequest(t, e, "reports with both workers busy")
	if got := cache.reads.Load(); got != reads {
		t.Fatalf("reports with both workers busy read the limit %d times", got-reads)
	}

	// At the end of the file nothing is planned: one read per refill
	// interval, not one per report.
	reads = cache.reads.Load()
	for pos := 2 * time.Hour; pos < 2*time.Hour+reserveRefill; pos += time.Second {
		h.m.PlaybackProgress(friend.ID, "limit-busy", movieKey, pos, "playing")
	}
	noReserveRequest(t, e, "reports at the end of the file")
	if got := cache.reads.Load(); got != reads+1 {
		t.Fatalf("30 reports at the end of the file read the limit %d times, want once", got-reads)
	}
	h.m.Stop(waiting.ID)
}

// A remux session set through the real setter keeps the previous reserve.
func TestRemuxSessionReserveIsUnchanged(t *testing.T) {
	h, e := newReserveHarness(t, &limitedCache{fakeCache: newFakeCache(), limit: 400_000_000})
	ps := h.prepare(owner, movieKey, "remux-reserve")
	e.finish = true
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
	h.m.PlaybackProgress(owner.ID, "remux-reserve", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 256<<20 {
		t.Fatalf("remux session reserve = %d bytes", c.Length)
	}
	reserveIdle(t, h)
	// A progressive remux keeps the previous figure: its finished window
	// counts without a durable check.
	if _, until, _ := reserveHeld(h, ps.ID); bufferedUntil(t, h, ps.ID) != until || until <= reserveAt {
		t.Fatalf("remux session advertised %v, want its window until %v", bufferedUntil(t, h, ps.ID), until)
	}
	h.m.Stop(ps.ID)
}

// The shortfall is logged when the cache share cuts a reserve, and once per
// refill interval when it leaves nothing.
func TestDirectPlayReserveLogsTheCacheShortfall(t *testing.T) {
	h, e := newReserveHarness(t, &limitedCache{fakeCache: newFakeCache(), limit: 1_200_000_000})
	log := captureReserveLog(h)
	ps := h.prepare(owner, movieKey, "short-reserve")
	h.m.PlaybackProgress(owner.ID, "short-reserve", movieKey, reserveAt, "playing")
	<-e.calls // the run logs before it asks
	lines := log.lines("source reserve limited by cache")
	if len(lines) != 1 || !strings.Contains(lines[0], " wantedBytes=3000000000 ") || !strings.Contains(lines[0], fmt.Sprintf(" shortBytes=%d ", 3_000_000_000-(300_000_000-reserveWarm))) || !strings.Contains(lines[0], " plannedBytes=300000000 ") {
		t.Fatalf("shortfall logged %q", lines)
	}
	h.m.Stop(ps.ID)

	h, e = newReserveHarness(t, &limitedCache{fakeCache: newFakeCache(), limit: 0})
	log = captureReserveLog(h)
	ps = h.prepare(owner, movieKey, "empty-reserve")
	for pos := reserveAt; pos <= reserveAt+reserveRefill; pos += time.Second {
		h.m.PlaybackProgress(owner.ID, "empty-reserve", movieKey, pos, "playing")
	}
	noReserveRequest(t, e, "a cache that keeps nothing")
	if lines := log.lines("source reserve limited by cache"); len(lines) != 2 || !strings.Contains(lines[0], " plannedBytes=0") {
		t.Fatalf("empty plans logged %q, want one per refill interval", lines)
	}
	h.m.Stop(ps.ID)
}

// The owner's fixed debrid read-ahead caps a direct play from an HTTP
// source too.
func TestDirectPlayReserveHonorsFixedReadAheadOnHTTP(t *testing.T) {
	h, e := newReserveHarness(t, nil)
	h.resolver.candidates[0].Protocol = core.ProtocolHTTP
	h.cfg.Debrid.ReadAheadChunks, h.cfg.Debrid.ChunkBytes = 4, 8<<20
	h.m.SetConfig(h.cfg)
	ps := h.prepare(owner, movieKey, "http-reserve")
	h.m.PlaybackProgress(owner.ID, "http-reserve", movieKey, reserveAt, "playing")
	if c := <-e.calls; c.Length != 32<<20 {
		t.Fatalf("HTTP reserve = %d bytes, want the fixed 32 MiB", c.Length)
	}
	h.m.Stop(ps.ID)
}

// A debrid run that ends with a block not on disk keeps its previous
// behaviour: the window rolls back and the next report tries again.
func TestDirectPlayAdaptiveUnavailableRunRetriesAsBefore(t *testing.T) {
	var e *adaptiveReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", reserveSize, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &adaptiveReserveEngine{Engine: h.engine, calls: make(chan adaptiveReserveCall, 8), result: core.ErrNotAvailable}
		h.testEngine = e
	})
	ps := h.prepare(owner, movieKey, "adaptive-unavailable")
	h.m.PlaybackProgress(owner.ID, "adaptive-unavailable", movieKey, reserveAt, "playing")
	<-e.calls
	reserveIdle(t, h)
	if from, until, _ := reserveHeld(h, ps.ID); until != from {
		t.Fatalf("an unavailable run holds %v..%v", from, until)
	}
	h.m.PlaybackProgress(owner.ID, "adaptive-unavailable", movieKey, reserveAt+time.Second, "playing")
	reserveIdle(t, h) // the slot is taken before the report returns
	select {
	case <-e.calls:
	default:
		t.Fatal("the next report did not try again")
	}
	h.m.Stop(ps.ID)
}

// A raw negative position plans from the start of the file.
func TestDirectPlayReserveClampsANegativePosition(t *testing.T) {
	h, e := newReserveHarness(t, nil)
	ps := h.prepare(owner, movieKey, "negative-reserve")
	h.m.PlaybackProgress(owner.ID, "negative-reserve", movieKey, -5*time.Second, "playing")
	if c := <-e.calls; c.Offset != 0 || c.Length != 300*reserveBps+reserveTail {
		t.Fatalf("reserve = %+v, want five minutes from the start", c)
	}
	if from, until, _ := reserveHeld(h, ps.ID); from != 0 || until != 5*time.Minute {
		t.Fatalf("reserve holds %v..%v, want 0..5m", from, until)
	}
	h.m.Stop(ps.ID)
}

// An encoder session's reserve requests are exactly the previous ones: the
// plain prefetch, never the durable check, no hold or cap after a failed
// run and no new log lines, sized and gated by the previous rule (replayed
// here from the copied previous sizing).
func TestEncoderSessionReserveRequestsAreUnchanged(t *testing.T) {
	const bps = 1_000_000 // long enough windows for the refill gate to matter
	var e *recordingReserveEngine
	h := newHarness(t, []*fakeRelease{mkv("A", bps*7200, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		e = &recordingReserveEngine{Engine: h.engine, calls: make(chan prefetchCall, 8), finish: true}
		h.testEngine = durableReserveEngine{e}
		h.testCache = &limitedCache{fakeCache: newFakeCache(), limit: 400_000_000}
	})
	results := []error{nil, errNotKept, nil, errors.New("article missing"), nil, errNotKept, errNotKept, nil}
	e.results = append([]error(nil), results...)
	log := captureReserveLog(h)
	ps := h.prepare(owner, movieKey, "hls-parity")
	h.tr.addHLS(ps.ID)
	g := h.m.lookup(ps.ID).current()
	tm, duration := g.timeMapSnapshot(), g.infoSnapshot().Duration
	floor, readAhead := h.m.swapLatency.target(), h.cfg.Cache.PlaybackReadAhead()

	var positions []time.Duration
	for pos := 600 * time.Second; pos <= 900*time.Second; pos += time.Second {
		positions = append(positions, pos)
	}
	for pos := 300 * time.Second; pos <= 420*time.Second; pos += 2 * time.Second { // a seek back
		positions = append(positions, pos)
	}
	positions = append(positions, -3*time.Second, 7195*time.Second, 7199*time.Second)

	var got, want []string
	held, has := time.Duration(0), false
	for _, pos := range positions {
		h.m.PlaybackProgress(owner.ID, "hls-parity", movieKey, pos, "playing")
		reserveIdle(t, h)
		select {
		case c := <-e.calls:
			got = append(got, fmt.Sprintf("%v:%d+%d", pos, c.Offset, c.Length))
		default:
		}
		// The previous rule, for a source with no delivery reports.
		at := pos // the raw report, negative included, as before
		lo, n, until := legacyReservePlan(tm, duration, at, floor, readAhead, 0, 0, false, nil)
		if n <= 0 || until <= at {
			continue
		}
		if has && at >= held-min(floor, readAhead) && at < held && at+30*time.Second <= held {
			continue
		}
		want = append(want, fmt.Sprintf("%v:%d+%d", pos, lo, n))
		var err error
		if len(results) > 0 {
			err, results = results[0], results[1:]
		}
		held, has = until, true
		if err != nil {
			held = at
		}
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("encoder reserve requests\n got %v\nwant %v", got, want)
	}
	if len(want) < 8 || len(want) > len(positions)/4 {
		t.Fatalf("%d requests for %d reports: the replay does not exercise the refill gate", len(want), len(positions))
	}
	if e.durable.Load() != 0 {
		t.Fatalf("encoder reserve made %d durable requests", e.durable.Load())
	}
	for _, msg := range []string{"source reserve not stored", "source reserve limited by cache"} {
		if lines := log.lines(msg); len(lines) != 0 {
			t.Fatalf("encoder reserve logged %q", lines)
		}
	}
	h.m.Stop(ps.ID)
}

// A run ended by its own cancellation (a seek away from it) is not a
// refusal: no "not stored" line, no hold. A seek cancels the session's own
// run even while both reserve workers are busy.
func TestDirectPlayReserveCancelledRunIsNotARefusal(t *testing.T) {
	h, e := newDurableReserveHarness(t, nil)
	log := captureReserveLog(h)
	a := h.prepare(owner, movieKey, "cancel-a")
	b := h.prepare(friend, movieKey, "cancel-b")
	h.m.PlaybackProgress(owner.ID, "cancel-a", movieKey, reserveAt, "playing")
	<-e.calls
	h.m.PlaybackProgress(friend.ID, "cancel-b", movieKey, reserveAt, "playing")
	<-e.calls
	// Both workers hold a run. A seeks back: its own run is cancelled at
	// once. Whether its worker frees in time for the seek itself to start
	// the next run depends on scheduling, so either outcome is accepted.
	h.m.PlaybackProgress(owner.ID, "cancel-a", movieKey, 100*time.Second, "playing")
	if from, _, _ := reserveHeld(h, a.ID); from != 100*time.Second {
		t.Fatalf("the seek left the old run's window (from %v)", from)
	}
	h.m.Stop(b.ID)
	waitActive(t, h, 1)
	// No hold: the next report runs a full-size reserve from the new
	// position, started by the seek or by this report.
	h.m.PlaybackProgress(owner.ID, "cancel-a", movieKey, 101*time.Second, "playing")
	if from, _, running := reserveHeld(h, a.ID); !running || from != 100*time.Second && from != 101*time.Second {
		t.Fatalf("after the seek the reserve runs %v from %v", running, from)
	}
	<-e.calls // its first slice: the plan is logged before it
	if sizes := plannedSizes(log); len(sizes) != 3 || sizes[2] != largeReserve {
		t.Fatalf("planned sizes %v, want an uncapped run after the seek", sizes)
	}
	h.m.Stop(a.ID)
	reserveIdle(t, h)
	if lines := log.lines("source reserve not stored"); len(lines) != 0 {
		t.Fatalf("cancelled runs logged as not stored: %q", lines)
	}
	drainCalls(e)
}
