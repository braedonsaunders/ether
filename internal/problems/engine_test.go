package problems

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type openedLog struct {
	mu   sync.Mutex
	refs []string
	re   []bool
}

func (o *openedLog) add(s Situation, reopened bool) {
	o.mu.Lock()
	o.refs = append(o.refs, s.Ref)
	o.re = append(o.re, reopened)
	o.mu.Unlock()
}

func (o *openedLog) len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.refs)
}

func newTestEngine(t *testing.T, opts Options) (*Engine, *clock, *openedLog) {
	t.Helper()
	s, _, c := newTestStore(t)
	opened := &openedLog{}
	opts.Store, opts.Now, opts.OnOpened = s, c.now, opened.add
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if opts.FlushEvery == 0 {
		opts.FlushEvery = 10 * time.Millisecond
	}
	e := NewEngine(opts)
	t.Cleanup(e.Close)
	return e, c, opened
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEngineObserveOpensOnceAndSummarizes(t *testing.T) {
	changed := make(chan struct{}, 16)
	e, c, opened := newTestEngine(t, Options{OnChange: func() { changed <- struct{}{} }})
	e.Start()
	for range 5 {
		e.Observe(limitSignal(c, "NZBGeek"))
	}
	waitFor(t, "the situation", func() bool {
		sum := e.Summary()
		return len(sum.Recent) == 1 && sum.Recent[0].Count == 5
	})
	sum := e.Summary()
	if sum.Warning != 1 || len(sum.Recent) != 1 || sum.Recent[0].Count != 5 || sum.Recent[0].Cause != CauseIndexerLimit {
		t.Fatalf("summary = %+v", sum)
	}
	if opened.len() != 1 {
		t.Fatalf("opened %d times, want once", opened.len())
	}
	select {
	case <-changed:
	default:
		t.Fatal("OnChange did not run")
	}
}

func TestEngineRefIsSynchronousAndStable(t *testing.T) {
	e, c, opened := newTestEngine(t, Options{})
	e.Start()
	ref := e.Ref(context.Background(), limitSignal(c, "NZBGeek"))
	if ref == "" {
		t.Fatal("no ref")
	}
	if again := e.Ref(context.Background(), limitSignal(c, "nzbgeek")); again != ref {
		t.Fatalf("second ref = %q, want %q", again, ref)
	}
	// A player error that cannot name the indexer joins the open situation.
	unnamed := indexerLimitSignal("", "indexer daily budget exhausted")
	if got := e.Ref(context.Background(), unnamed); got != ref {
		t.Fatalf("unnamed ref = %q, want %q", got, ref)
	}
	if opened.len() != 1 {
		t.Fatalf("opened %d times", opened.len())
	}
	id, _ := ParseRef(ref)
	if _, err := e.SetStatus(context.Background(), id, StatusResolved); err != nil {
		t.Fatal(err)
	}
	if got := e.Ref(context.Background(), limitSignal(c, "NZBGeek")); got != ref {
		t.Fatalf("ref after reopen = %q", got)
	}
	waitFor(t, "the reopen notice", func() bool { return opened.len() == 2 })
	if !opened.re[1] {
		t.Fatal("second notice was not a reopen")
	}
}

func TestEngineMutedSituationDoesNotNotify(t *testing.T) {
	e, c, opened := newTestEngine(t, Options{})
	e.Start()
	ref := e.Ref(context.Background(), limitSignal(c, "NZBGeek"))
	id, _ := ParseRef(ref)
	if _, err := e.SetStatus(context.Background(), id, StatusMuted); err != nil {
		t.Fatal(err)
	}
	e.Observe(limitSignal(c, "NZBGeek"))
	waitFor(t, "the muted count", func() bool {
		s, _ := e.Store().Get(context.Background(), id)
		return s.Count == 2
	})
	if opened.len() != 1 {
		t.Fatalf("muted situation notified: %d", opened.len())
	}
	if sum := e.Summary(); sum.Open != 0 || sum.Muted != 1 {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestEngineInfoSituationDoesNotNotify(t *testing.T) {
	e, c, opened := newTestEngine(t, Options{})
	e.Start()
	sig, ok := AbandonedPlaySignal(AbandonedPlay{At: c.now(), Viewer: "Ana", Title: "Dune", Waited: time.Minute})
	if !ok {
		t.Fatal("abandoned play not reported")
	}
	e.Observe(sig)
	waitFor(t, "the info situation", func() bool { return e.Summary().Info == 1 })
	if opened.len() != 0 {
		t.Fatal("info situation notified")
	}
}

func TestEngineDropsWhenQueueIsFull(t *testing.T) {
	e, c, _ := newTestEngine(t, Options{QueueSize: 2})
	// Not started: nothing drains the queue.
	for range 5 {
		e.Observe(limitSignal(c, "NZBGeek"))
	}
	if got := e.Summary().Dropped; got != 3 {
		t.Fatalf("dropped = %d, want 3", got)
	}
}

func TestEngineRecoveredResolves(t *testing.T) {
	e, c, _ := newTestEngine(t, Options{})
	e.Start()
	outage := Signal{At: c.now(), Category: CategorySources, Cause: CauseIndexerOutage, Subject: "NZBGeek", Title: "Indexer NZBGeek is down", Severity: SeverityError}
	ref := e.Ref(context.Background(), outage)
	e.Recovered(context.Background(), Signal{Category: CategorySources, Cause: CauseIndexerOutage, Subject: "nzbgeek"})
	id, _ := ParseRef(ref)
	s, err := e.Store().Get(context.Background(), id)
	if err != nil || s.Status != StatusResolved {
		t.Fatalf("after recovery = %+v, %v", s, err)
	}
	if e.Summary().Open != 0 {
		t.Fatal("summary still counts the recovered situation")
	}
}

func TestEngineAttachesRelatedLogs(t *testing.T) {
	tap := NewLogTap()
	e, c, _ := newTestEngine(t, Options{Logs: tap})
	logger := slog.New(tap.Wrap(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})))
	logger.Warn("newznab search refused", "indexer", "NZBGeek", "status", 429)
	logger.Warn("unrelated warning", "component", "cache")
	sig := limitSignal(c, "NZBGeek")
	sig.At = time.Now()
	ref := e.Ref(context.Background(), sig)
	id, _ := ParseRef(ref)
	occ, _ := e.Store().Occurrences(context.Background(), id)
	if len(occ) != 1 || len(occ[0].Details.Logs) != 1 || occ[0].Details.Logs[0].Message != "newznab search refused" {
		t.Fatalf("occurrence logs = %+v", occ)
	}
}

// One failed play is reported twice, by the request path and by its
// session; it counts once and keeps the "never started" wording.
func TestEngineFoldsTwoReportsOfOnePlay(t *testing.T) {
	e, c, _ := newTestEngine(t, Options{FlushEvery: time.Hour})
	e.Start()
	session, ok := FailedPlaySignal(failedPlay("no_release", "playback", "not available yet"), c.now(), "")
	if !ok {
		t.Fatal("session failure was not a problem")
	}
	attempt := failedPlay("no_release", "plan", "not available yet")
	attempt.SessionID, attempt.PlayID = "", ""
	plan, _ := FailedPlaySignal(attempt, c.now(), "")
	e.Observe(session)
	e.Observe(plan)
	e.Close()
	s, err := e.Store().Get(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if s.Count != 1 || !strings.Contains(s.Summary, "never started") {
		t.Fatalf("situation = count %d summary %q, want one never-started play", s.Count, s.Summary)
	}
	occ, err := e.Store().Occurrences(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(occ) != 1 || occ[0].Details.SessionID != "p1" {
		t.Fatalf("occurrences = %+v, want one with the session id", occ)
	}
}

// The second report folds in even after the first was written; a new play
// of the same title later counts again.
func TestEngineFoldsAcrossWritesAndCountsLaterPlays(t *testing.T) {
	e, c, _ := newTestEngine(t, Options{})
	e.Start()
	count := func() int {
		s, err := e.Store().Get(context.Background(), 1)
		if err != nil {
			return 0
		}
		return s.Count
	}
	first, _ := FailedPlaySignal(failedPlay("no_release", "playback", "not available yet"), c.now(), "")
	e.Observe(first)
	waitFor(t, "the first play", func() bool { return count() == 1 })
	c.add(3 * time.Second)
	again, _ := FailedPlaySignal(failedPlay("no_release", "plan", "not available yet"), c.now(), "")
	e.Observe(again)
	c.add(time.Minute)
	later, _ := FailedPlaySignal(failedPlay("no_release", "plan", "not available yet"), c.now(), "")
	e.Observe(later)
	waitFor(t, "the later play", func() bool { return count() == 2 })
	e.Close()
	if n := count(); n != 2 {
		t.Fatalf("count = %d, want 2", n)
	}
}

// A viewer who presses Play again at once starts a new play: it counts,
// and the same play reported twice still folds once.
func TestEngineCountsAQuickRetry(t *testing.T) {
	e, c, _ := newTestEngine(t, Options{FlushEvery: time.Hour})
	e.Start()
	report := func(stage, id string) Signal {
		p := failedPlay("no_release", stage, "not available yet")
		p.SessionID, p.PlayID = id, id
		sig, _ := FailedPlaySignal(p, c.now(), "")
		return sig
	}
	e.Observe(report("playback", "p1"))
	e.Observe(report("plan", ""))
	c.add(2 * time.Second)
	e.Observe(report("playback", "p2"))
	e.Observe(report("plan", ""))
	e.Close()
	s, err := e.Store().Get(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if s.Count != 2 {
		t.Fatalf("count = %d, want 2 plays", s.Count)
	}
}
