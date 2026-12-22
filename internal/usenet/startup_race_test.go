package usenet

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// raceFarm starts n servers, in route order, each answering after latency.
func raceFarm(t *testing.T, n int, latency time.Duration) ([]*nntptest.Server, []config.UsenetProvider) {
	t.Helper()
	var servers []*nntptest.Server
	var providers []config.UsenetProvider
	for i := range n {
		s := nntptest.Start(t, nntptest.Options{Latency: latency})
		p := s.Provider(string(rune('a'+i)), 2)
		p.Priority = i
		servers = append(servers, s)
		providers = append(providers, p)
	}
	return servers, providers
}

func startupCtx(ctx context.Context) context.Context { return core.WithStartupArticle(ctx) }

func onBody(fault nntptest.Fault) nntptest.FaultFunc {
	return func(cmd, _ string) nntptest.Fault {
		if cmd == "BODY" {
			return fault
		}
		return nntptest.Fault{}
	}
}

func wantBody(t *testing.T, f *Fetcher, id, want string) time.Duration {
	t.Helper()
	start := time.Now()
	got, err := f.Body(startupCtx(context.Background()), id, nil, core.PriorityLive)
	if err != nil || string(got) != want {
		t.Fatalf("Body = %d bytes, %v", len(got), err)
	}
	return time.Since(start)
}

// Two of the nine are paid accounts, as on a real server. Every provider is
// asked once, nobody gets a STAT and absence is confirmed.
func TestStartupRaceMissingEverywhere(t *testing.T) {
	const id = "gone@x"
	for _, prio := range []core.Priority{core.PriorityLive, core.PriorityPrefetch} {
		servers, providers := raceFarm(t, 9, 200*time.Millisecond)
		providers[7].Backfill, providers[8].Backfill = true, true
		f := newFetcher(t, providers, Options{})
		ctx, ev := core.WithReleaseEvidence(startupCtx(context.Background()))
		start := time.Now()
		_, err := f.Body(ctx, id, nil, prio)
		took := time.Since(start)
		if !errors.Is(err, core.ErrArticleMissing) || !ev.HasConfirmedAbsence(id) {
			t.Fatalf("err = %v, confirmed %v", err, ev.HasConfirmedAbsence(id))
		}
		for i, s := range servers {
			if s.BodyRequests(id) != 1 || s.Stats().Commands["STAT"] != 0 {
				t.Fatalf("provider %d: BODY %d STAT %d, want 1 and 0", i, s.BodyRequests(id), s.Stats().Commands["STAT"])
			}
		}
		t.Logf("prio %v took %v", prio, took)
		if took > 3500*time.Millisecond {
			t.Fatalf("took %v", took)
		}
	}
}

// Without the marker, and for cache fill, the walk stops at the first
// provider that has the article: nobody after it is asked.
func TestStartupRaceNeedsMarker(t *testing.T) {
	const id = "late@x"
	for name, ctx := range map[string]context.Context{
		"unmarked":   context.Background(),
		"cache fill": core.WithUsenetCacheFill(startupCtx(context.Background())),
	} {
		servers, providers := raceFarm(t, 5, 0)
		addSeg(t, servers[1], id, []byte("payload"))
		f := newFetcher(t, providers, Options{})
		if _, err := f.Body(ctx, id, nil, core.PriorityPrefetch); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for i, s := range servers[2:] {
			if s.BodyRequests(id) != 0 {
				t.Fatalf("%s: provider %d was asked", name, i+2)
			}
		}
	}
}

func TestStartupRaceLaterProviderHasIt(t *testing.T) {
	const id = "late@x"
	servers, providers := raceFarm(t, 8, 200*time.Millisecond)
	addSeg(t, servers[5], id, []byte("payload"))
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, "payload")
	if servers[5].BodyRequests(id) != 1 {
		t.Fatalf("BODY requests = %d, want 1", servers[5].BodyRequests(id))
	}
}

// A paid account is not asked while an unmetered one can serve the article,
// and is asked when none can.
func TestStartupRacePaidAccountsGoLast(t *testing.T) {
	const id = "both@x"
	servers, providers := raceFarm(t, 5, 0)
	providers[1].Backfill, providers[2].Metered = true, true
	providers[1].Priority, providers[2].Priority = 8, 9
	addSeg(t, servers[1], id, []byte("payload"))
	addSeg(t, servers[4], id, []byte("payload"))
	servers[4].SetFault(onBody(nntptest.Fault{Delay: 300 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, "payload")
	if servers[1].BodyRequests(id) != 0 || servers[2].BodyRequests(id) != 0 {
		t.Fatal("a paid account was asked although an unmetered one had it")
	}

	const only = "only@x"
	addSeg(t, servers[1], only, []byte("paid"))
	if took := wantBody(t, f, only, "paid"); took > 900*time.Millisecond {
		t.Fatalf("took %v; the head start should end once all others refused", took)
	}
}

// A paid account that has to dial first gets the full time, not what the
// unmetered ones left over.
func TestStartupRacePaidAccountsGetTheirOwnTime(t *testing.T) {
	const id = "slowpaid@x"
	servers, providers := raceFarm(t, 4, 0)
	providers[3].Backfill = true
	addSeg(t, servers[3], id, []byte("payload"))
	servers[1].SetFault(onBody(nntptest.Fault{Delay: 1500 * time.Millisecond, Code: 430, Text: "no such article"}))
	servers[3].SetFault(onBody(nntptest.Fault{Delay: 2400 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, "payload")
	if n := servers[3].BodyRequests(id); n != 1 {
		t.Fatalf("the paid account was asked %d times, want 1", n)
	}
}

// A provider that hangs does not hold up one that sends.
func TestStartupRaceFirstSenderWins(t *testing.T) {
	const id = "late@x"
	servers, providers := raceFarm(t, 6, 0)
	addSeg(t, servers[3], id, []byte("payload"))
	servers[1].SetFault(onBody(nntptest.Fault{Delay: 2600 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	if took := wantBody(t, f, id, "payload"); took > 1500*time.Millisecond {
		t.Fatalf("took %v", took)
	}
}

// When the first sender breaks off, the ordinary loop still finds the copy.
func TestStartupRaceWinnerFails(t *testing.T) {
	const id = "cut@x"
	payload := bytes.Repeat([]byte("x"), 200<<10)
	servers, providers := raceFarm(t, 5, 0)
	addSeg(t, servers[2], id, payload)
	addSeg(t, servers[4], id, payload)
	servers[2].SetFault(onBody(nntptest.Fault{Truncate: true}))
	servers[4].SetFault(onBody(nntptest.Fault{Delay: 200 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, string(payload))
}

// Several providers send at once: the caller gets one intact article and no
// provider is blamed for losing.
func TestStartupRaceLosersAreNotFailures(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefgh"), 80<<10)
	servers, providers := raceFarm(t, 6, 0)
	providers[4].Backfill, providers[5].Backfill = true, true
	for _, s := range servers[1:] {
		for _, id := range []string{"a@x", "b@x", "c@x"} {
			addSeg(t, s, id, payload)
		}
	}
	f := newFetcher(t, providers, Options{})
	for _, id := range []string{"a@x", "b@x", "c@x"} {
		wantBody(t, f, id, string(payload))
	}
	time.Sleep(200 * time.Millisecond)
	for _, p := range f.order() {
		if n := p.errs.Load(); n != 0 || p.brk.allow() != nil {
			t.Fatalf("%s: %d errors, breaker %v", p.cfg.Name, n, p.brk.allow())
		}
	}
}

// A provider that gave no answer is never a miss.
func TestStartupRaceUndecidedIsNotMissing(t *testing.T) {
	const id = "hang@x"
	servers, providers := raceFarm(t, 5, 0)
	servers[3].SetFault(onBody(nntptest.Fault{Code: 400, Text: "service unavailable"}))
	f := newFetcher(t, providers, Options{})
	_, err := f.Body(startupCtx(context.Background()), id, nil, core.PriorityLive)
	if err == nil || errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v, want a failure that is not ErrArticleMissing", err)
	}
}

func TestStartupRaceCallerCancel(t *testing.T) {
	const id = "gone@x"
	servers, providers := raceFarm(t, 6, 0)
	for _, s := range servers[1:] {
		s.SetFault(onBody(nntptest.Fault{Delay: 2600 * time.Millisecond}))
	}
	f := newFetcher(t, providers, Options{})
	ctx, cancel := context.WithCancel(startupCtx(context.Background()))
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, err := f.Body(ctx, id, nil, core.PriorityLive)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Fatalf("took %v after cancel", took)
	}
}

// Play's early warm and its open read the same article one after the other.
// The second read starts from the refusals the first one left behind.
func TestStartupRaceCountsRememberedRefusals(t *testing.T) {
	const id = "gone@x"
	servers, providers := raceFarm(t, 8, 0)
	f := newFetcher(t, providers, Options{})
	for _, p := range f.order()[:4] {
		f.noteMissing("<"+id+">", p) // the fetcher's normalised form
	}
	_, err := f.Body(startupCtx(context.Background()), id, nil, core.PriorityLive)
	if !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("err = %v, want ErrArticleMissing", err)
	}
	for i, s := range servers {
		want := 1
		if i < 4 {
			want = 0
		}
		if s.BodyRequests(id) != want {
			t.Fatalf("provider %d: BODY %d, want %d", i, s.BodyRequests(id), want)
		}
	}
}

// Playback drops a source that receives nothing for four seconds, so the
// winner's bytes must be reported while they arrive.
func TestStartupRaceReportsProgress(t *testing.T) {
	const id = "progress@x"
	payload := bytes.Repeat([]byte("x"), 300<<10)
	servers, providers := raceFarm(t, 4, 0)
	addSeg(t, servers[2], id, payload)
	f := newFetcher(t, providers, Options{})
	var received atomic.Int64
	ctx := core.WithSourceProgress(startupCtx(context.Background()), &core.SourceProgress{
		Received: func(n int) { received.Add(int64(n)) },
	})
	// Not live: a live fetch counts through its own path as well.
	if _, err := f.Body(ctx, id, nil, core.PriorityPrefetch); err != nil {
		t.Fatal(err)
	}
	if n := received.Load(); n < int64(len(payload)) {
		t.Fatalf("reported %d bytes of %d", n, len(payload))
	}
}

// The pool's own retry of a broken winner is used, not thrown away.
func TestStartupRaceWinnerRetryCounts(t *testing.T) {
	const id = "break@x"
	payload := bytes.Repeat([]byte("x"), 200<<10)
	servers, providers := raceFarm(t, 4, 0)
	providers[3].Backfill = true
	addSeg(t, servers[3], id, payload)
	var asked atomic.Int64
	servers[3].SetFault(func(cmd, _ string) nntptest.Fault {
		return nntptest.Fault{Truncate: cmd == "BODY" && asked.Add(1) == 1}
	})
	f := newFetcher(t, providers, Options{})
	wantBody(t, f, id, string(payload))
	if n := asked.Load(); n != 2 {
		t.Fatalf("the paid account was asked %d times, want 2", n)
	}
}

// A caller that gives up keeps the refusals it already paid for.
func TestStartupRaceCancelKeepsRefusals(t *testing.T) {
	const id = "gone@x"
	servers, providers := raceFarm(t, 6, 0)
	servers[5].SetFault(onBody(nntptest.Fault{Delay: 2600 * time.Millisecond}))
	f := newFetcher(t, providers, Options{})
	ctx, cancel := context.WithTimeout(startupCtx(context.Background()), 500*time.Millisecond)
	defer cancel()
	if _, err := f.Body(ctx, id, nil, core.PriorityLive); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	// The live path returns before its fetch has finished its bookkeeping.
	deadline := time.Now().Add(time.Second)
	for len(f.misses.get("<"+id+">")) < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(f.misses.get("<" + id + ">")); n != 5 {
		t.Fatalf("remembered %d refusals, want 5", n)
	}
}
