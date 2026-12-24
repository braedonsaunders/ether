package runner

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// told collects what the leader tells; it fails while broken is set.
type told struct {
	mu     sync.Mutex
	counts []int
	broken bool
}

func (h *harness) owner() *told {
	o := &told{}
	h.alerts = &Alerts{Configured: func() map[string]string { return nil }, Announce: func(_ context.Context, a keep.Alert) (func(context.Context, *sql.Tx) error, func(), error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.broken {
			return nil, nil, errors.New("no channel can be read")
		}
		return func(context.Context, *sql.Tx) error { return nil }, func() {
			o.mu.Lock()
			o.counts = append(o.counts, a.Count)
			o.mu.Unlock()
		}, nil
	}}
	return o
}

func (o *told) is(t *testing.T, what string, want ...int) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if !slices.Equal(o.counts, want) {
		t.Errorf("%s: told %v, want %v", what, o.counts, want)
	}
}

func (o *told) breaks(v bool) {
	o.mu.Lock()
	o.broken = v
	o.mu.Unlock()
}

func (h *harness) failJobs() {
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: Exhausted} }
}

// kept stores titles with a job each, before the runner starts.
func (h *harness) kept(n int64) {
	for i := range n {
		k := must(h.view.Add(h.t.Context(), keep.Keep{TitleKey: core.MovieKey(i + 1)}, reason))
		must(h.view.AddJob(h.t.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	}
}

func (h *harness) until(what string, s sleep, least, most time.Duration) sleep {
	h.t.Helper()
	if !s.armed || s.wait < least || s.wait > most {
		h.t.Fatalf("%s: sleeps %+v, want %v to %v", what, s, least, most)
	}
	return s
}

// The leader sleeps until a warning has stood long enough, tells it, and has
// nothing more to do for it; the next leader does not tell it again.
func TestAlertDeadline(t *testing.T) {
	h := newHarness(t)
	o := h.owner()
	h.failJobs()
	h.kept(2)
	h.start()
	s := h.until("two warn", h.settle(), 10*time.Minute, 20*time.Minute)
	o.is(t, "before its time")
	h.elapse(s)
	h.until("told", h.settle(), time.Hour, 48*time.Hour) // the jobs' next search
	o.is(t, "at its time", 2)
	h.stop()
	h.start()
	h.until("the next leader", h.settle(), time.Hour, 48*time.Hour)
	o.is(t, "the next leader", 2)
}

// With nothing kept the leader compares once, arms no timer and reads nothing
// more.
func TestAlertNothingKept(t *testing.T) {
	h := newHarness(t)
	o := h.owner()
	h.start()
	h.quiet(h.idle())
	o.is(t, "nothing kept")
}

// A message that fails is tried again at its own time, and takes no other work
// with it.
func TestAlertFailure(t *testing.T) {
	h := newHarness(t)
	o := h.owner()
	o.breaks(true)
	h.failJobs()
	h.kept(1)
	h.start()
	h.elapse(h.settle())
	s := h.until("failed", h.settle(), alertRetry, alertRetry)
	h.elapse(s)
	h.until("failed again", h.settle(), alertRetry, alertRetry)
	other := h.job(2, keep.Job{})
	h.until("other work", h.settle(), alertRetry, alertRetry)
	if h.visited(other.ID) != 1 {
		t.Fatal("a job waited for the message")
	}
	o.breaks(false)
	h.elapse(s)
	h.settle()
	o.is(t, "tried again", 1)
}

// pickedFilm keeps a film with a copy a person picked, and returns how an open
// of it is noted on s.
func pickedFilm(t *testing.T, s *keep.Store) (note func(reason string)) {
	ctx := t.Context()
	k := must(s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, reason))
	hold := must(s.PutHold(ctx, keep.Hold{Protocol: "usenet", ContentKey: "pre:film"}))
	check(t, s.Bind(ctx, keep.Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: hold.ID, BoundBy: keep.BoundByPick, FilePath: "f"}))
	b := must(s.Bindings(ctx, k.ID))[0]
	return func(reason string) {
		t.Helper()
		if !must(s.RecordOpen(ctx, k.ID, k.TitleKey, b.Revision, 1, reason)) {
			t.Fatal("no note")
		}
	}
}

// A picked copy that did not open wakes the leader: nothing else would.
func TestAlertAfterFailedOpen(t *testing.T) {
	h := newHarness(t)
	o := h.owner()
	note := pickedFilm(t, h.s)
	h.start()
	h.idle()
	note("gone")
	h.elapse(h.until("noted", h.settle(), 10*time.Minute, 20*time.Minute))
	h.idle()
	o.is(t, "the pick that did not open", 1)
}

// So does one noted on a server that never leads, over the cluster's bus. The
// leader is there alone first, and nothing but the note is published.
func TestAlertFromPostgresSpecialist(t *testing.T) {
	node := pgNodes(t)
	a, adb := node("a")
	h := &harness{t: t, db: adb, s: keep.NewStore(adb, nil), view: keep.NewStore(adb, nil), cl: a, slept: make(chan sleep, 256), visits: map[int64]int{}, clock: &fakeClock{at: epoch}}
	h.owner()
	h.start()
	h.idle()
	b, bdb := node("b")
	other := Runner{Store: keep.NewStore(bdb, nil), Cluster: b}
	note := pickedFilm(t, other.Store)
	t.Cleanup(other.WakeLeader())
	note("gone")
	s := h.settle()
	for !s.armed { // a term that began again, or a listener that came back
		s = h.settle()
	}
	h.until("noted elsewhere", s, time.Second, 20*time.Minute)
}

// The leader tells of a list that grew suddenly at its time, once, and goes back to
// sleep.
func TestAlertListAsks(t *testing.T) {
	h := newHarness(t)
	o := h.owner()
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: NoRelease} }
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	in := keep.ListReading{Titles: []core.RatingKey{core.MovieKey(1)}, Stamp: keep.ListStamp{"a": "1"}, Settled: true}
	h.lists = func(s *keep.Store) *keep.Lists {
		return &keep.Lists{Store: s, Profile: profile, Read: func(context.Context, string) (keep.ListReading, error) { return in, nil }}
	}
	svc := keep.Service{Store: h.s, ProfileFor: profile, ListNeeds: nothingMissing}
	must(svc.SwitchOnList(t.Context(), keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: "a:1"}))
	h.start()
	s := h.until("one title", h.settle(), 50*time.Minute, time.Hour)
	for n := int64(2); n <= 41; n++ {
		in.Titles = append(in.Titles, core.MovieKey(n))
	}
	in.Stamp = keep.ListStamp{"a": "2"}
	h.elapse(s)
	s = h.until("it grew", h.settle(), 10*time.Minute, 20*time.Minute)
	o.is(t, "before its time")
	h.elapse(s)
	h.until("told", h.settle(), 30*time.Minute, time.Hour)
	o.is(t, "at its time", 40)
}
