package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A job parked because adds were off runs as soon as an account here takes
// Keep adds, at the two moments that can happen: a term starts (a restart
// with a kind switched on) or the provider accounts changed. Any other turn
// leaves its wait alone, and with no account taking adds nothing wakes.
func TestWakeAddsOffJobs(t *testing.T) {
	for _, on := range []bool{true, false} {
		for _, moment := range []string{"term start", "accounts changed", "other turn"} {
			t.Run(fmt.Sprintf("%s/adds on %t", moment, on), func(t *testing.T) {
				h := newHarness(t)
				ctx := t.Context()
				var adds atomic.Bool
				// Other turn: adds are on from the start and the start's
				// wake is done; a job that parks after it waits.
				adds.Store(on && moment != "accounts changed")
				h.addsOn = adds.Load
				h.rec = &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
					panic("unexpected account read")
				}}
				parked := keep.Job{Status: keep.JobParked, Outcome: keep.JobAddsOff}
				var j keep.Job
				if moment != "other turn" {
					parked.WaitUntil = h.now().Add(6 * time.Hour)
					j = h.job(1, parked)
				}
				h.start()
				s := h.settle()
				switch moment {
				case "accounts changed":
					if h.visited(j.ID) != 0 || s.wait != 6*time.Hour {
						t.Fatalf("woke before adds came on: visited %d, wait %v", h.visited(j.ID), s.wait)
					}
					adds.Store(on)
					Runner{Store: h.s, Reconcile: h.rec}.AccountsChanged(ctx)
					s = h.settle()
				case "other turn":
					parked.WaitUntil = h.now().Add(6 * time.Hour)
					j = h.job(1, parked) // a turn with no account change
					s = h.settle()
				}
				woke := on && moment != "other turn"
				got := must(h.view.Job(ctx, j.ID))
				if (h.visited(j.ID) == 1) != woke {
					t.Fatalf("visited %d times, want woken %t: %+v", h.visited(j.ID), woke, got)
				}
				if !woke && (got.Status != keep.JobParked || !got.WaitUntil.Equal(parked.WaitUntil) || s.wait != 6*time.Hour) {
					t.Fatalf("the wait moved: %+v, sleeping %v", got, s.wait)
				}
				h.quiet(s)
			})
		}
	}
}

// A leader that is to wait reads and runs nothing before, and then does what came
// meanwhile. One that stops first never begins.
func TestLeaderWaitsToBegin(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped %t", stopped), func(t *testing.T) {
			h := newHarness(t)
			waits, begin := make(chan struct{}), make(chan struct{})
			h.begin = func(ctx context.Context) error {
				close(waits)
				select {
				case <-begin:
				case <-ctx.Done():
				}
				return ctx.Err()
			}
			first := h.job(1, keep.Job{Status: keep.JobQueued})
			h.start()
			<-waits
			second := h.job(2, keep.Job{Status: keep.JobQueued})
			if stopped {
				h.stop()
			}
			h.mu.Lock()
			reads := slices.Clone(h.reads)
			h.mu.Unlock()
			if len(reads) != 0 || h.visited(first.ID)+h.visited(second.ID) != 0 {
				t.Fatalf("began before: %v", reads)
			}
			if stopped {
				return
			}
			close(begin)
			h.settle()
			if h.visited(first.ID) != 1 || h.visited(second.ID) != 1 {
				t.Errorf("visited %d and %d times", h.visited(first.ID), h.visited(second.ID))
			}
		})
	}
}

// A wake owed since the start while no account took adds runs on the
// first turn one does, whatever woke that turn.
func TestWakeAddsOffOwedUntilAddsOn(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	var adds atomic.Bool
	h.addsOn = adds.Load
	j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobAddsOff, WaitUntil: h.now().Add(6 * time.Hour)})
	h.start()
	if s := h.settle(); h.visited(j.ID) != 0 || s.wait != 6*time.Hour {
		t.Fatalf("woke with adds off: %+v", s)
	}
	adds.Store(true)
	h.job(2, keep.Job{})
	h.settle()
	if got := must(h.view.Job(ctx, j.ID)); h.visited(j.ID) != 1 {
		t.Fatalf("visited %d times: %+v", h.visited(j.ID), got)
	}
}

// The wake only saves parked jobs the rest of their wait, so a wake the
// store fails never stops the runner: the turn goes on and runs the other
// due work, reports the failure (the first retry sleep), and a later turn
// wakes the parked job once the store answers. The same at a term's start
// and after an account change.
func TestWakeAddsOffRetried(t *testing.T) {
	for _, moment := range []string{"term start", "accounts changed"} {
		t.Run(moment, func(t *testing.T) {
			h := newHarness(t)
			if h.hooks == nil {
				t.Skip("statement failures are injected on SQLite")
			}
			ctx := t.Context()
			var adds atomic.Bool
			adds.Store(moment == "term start")
			h.addsOn = adds.Load
			h.rec = &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
				panic("unexpected account read")
			}}
			parked := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobAddsOff, WaitUntil: h.now().Add(6 * time.Hour)})
			other := keep.Job{} // due at the start
			if moment == "accounts changed" {
				other = keep.Job{Status: keep.JobParked, WaitUntil: h.now().Add(time.Hour)}
			}
			o := h.job(2, other)
			if moment == "term start" {
				h.failing("due_at>retry_at")
				h.start()
			} else {
				h.start()
				if s := h.settle(); h.visited(o.ID) != 0 || s.wait != time.Hour {
					t.Fatalf("before the change: %+v", s)
				}
				h.failing("due_at>retry_at")
				h.clock.add(time.Hour) // the other job is due; nothing fires
				adds.Store(true)
				Runner{Store: h.s, Reconcile: h.rec}.AccountsChanged(ctx)
			}
			s := h.settle()
			if h.visited(o.ID) != 1 || h.visited(parked.ID) != 0 || !s.armed || s.wait != retryFirst {
				t.Fatalf("after the failed wake: other visited %d, parked %d, slept %+v, want the %v retry", h.visited(o.ID), h.visited(parked.ID), s, retryFirst)
			}
			h.hooks.fail.Store(nil)
			h.elapse(s)
			h.settle()
			if h.visited(parked.ID) != 1 {
				t.Fatalf("parked job visited %d times after the store answered", h.visited(parked.ID))
			}
		})
	}
}

// The jobs the wake finds are the ones the runner parks: an automatic or
// picked job whose pass finds adds off parks adds-off, and runs again on
// the turn after adds come on, its pick kept.
func TestWakeAddsOffParkedByRunner(t *testing.T) {
	for _, picked := range []bool{false, true} {
		t.Run(fmt.Sprintf("picked=%t", picked), func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			var adds atomic.Bool
			h.addsOn = adds.Load
			h.rec = &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
				panic("unexpected account read")
			}}
			h.step = func(context.Context, keep.Job) Result {
				if adds.Load() {
					return Result{Verdict: Matched}
				}
				return Result{Verdict: AddsOff}
			}
			in := keep.Job{}
			if picked {
				in = keep.Job{Reason: keep.ReasonPicked, ResumeRelease: pick}
			}
			j := h.job(1, in)
			h.start()
			s := h.settle()
			parked := must(h.view.Job(ctx, j.ID))
			if parked.Status != keep.JobParked || parked.Outcome != keep.JobAddsOff || parked.Park != "" || s.wait != 6*time.Hour || h.visited(j.ID) != 1 {
				t.Fatalf("not parked adds-off: %+v, sleeping %v", parked, s.wait)
			}
			if picked && (parked.Reason != keep.ReasonPicked || parked.ResumeRelease != pick) {
				t.Fatalf("pick lost: %+v", parked)
			}
			adds.Store(true)
			Runner{Store: h.s, Reconcile: h.rec}.AccountsChanged(ctx)
			h.settle()
			if got := must(h.view.Job(ctx, j.ID)); h.visited(j.ID) != 2 || got.Status != keep.JobDone {
				t.Fatalf("visited %d times: %+v", h.visited(j.ID), got)
			}
		})
	}
}

// A runner without account observation still wakes at a term's start.
func TestWakeAddsOffWithoutObservation(t *testing.T) {
	h := newHarness(t)
	h.addsOn = func() bool { return true }
	j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobAddsOff, WaitUntil: h.now().Add(6 * time.Hour)})
	h.start()
	h.settle()
	if h.visited(j.ID) != 1 {
		t.Fatalf("visited %d times", h.visited(j.ID))
	}
}

// An account that starts taking adds while the starting turn runs is not
// lost: whether it arrives before the turn reads the account change or
// after the turn decided there was nothing to wake, the parked job runs.
func TestWakeAddsOffAccountDuringStart(t *testing.T) {
	for _, at := range []string{"requeue-parked", "availability check", "walk"} {
		t.Run(at, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			var adds atomic.Bool
			var checked sync.Once
			h.addsOn = func() bool {
				on := adds.Load()
				if at == "availability check" {
					// The account arrives just after the first check said no.
					checked.Do(func() {
						adds.Store(true)
						Runner{Store: h.s, Reconcile: h.rec}.AccountsChanged(ctx)
					})
				}
				return on
			}
			h.rec = &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
				panic("unexpected account read")
			}}
			j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobAddsOff, WaitUntil: h.now().Add(6 * time.Hour)})
			var once sync.Once
			h.onRead = func(int) {
				h.mu.Lock()
				last := h.reads[len(h.reads)-1]
				h.mu.Unlock()
				if last == at {
					once.Do(func() {
						adds.Store(true) // the account is saved, then the runner told
						Runner{Store: h.s, Reconcile: h.rec}.AccountsChanged(ctx)
					})
				}
			}
			h.start()
			for range 3 {
				if h.visited(j.ID) == 1 {
					break
				}
				h.settle()
			}
			if h.visited(j.ID) != 1 {
				t.Fatalf("visited %d times", h.visited(j.ID))
			}
		})
	}
}

// A wake that keeps failing is retried on the runner's ordinary retry
// sleeps; when the store answers again the parked job runs.
func TestWakeAddsOffSevenFailures(t *testing.T) {
	h := newHarness(t)
	if h.hooks == nil {
		t.Skip("statement failures are injected on SQLite")
	}
	h.addsOn = func() bool { return true }
	j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobAddsOff, WaitUntil: h.now().Add(6 * time.Hour)})
	h.failing("due_at>retry_at")
	h.start()
	s := h.settle()
	// The seventh failure and one beyond the ordinary retry limit still
	// keep their own retry (capped), never the six-hour park.
	for i := 1; i <= retryTries+1; i++ {
		if !s.armed || s.wait != min(retryFirst<<min(i-1, retryTries), retryLast) || h.visited(j.ID) != 0 {
			t.Fatalf("failure %d: slept %+v, visited %d", i, s, h.visited(j.ID))
		}
		h.elapse(s)
		s = h.settle()
	}
	h.hooks.fail.Store(nil)
	h.elapse(s)
	h.settle()
	if h.visited(j.ID) != 1 {
		t.Fatalf("visited %d times after the store answered", h.visited(j.ID))
	}
}

// A wake that fails on every turn changes nothing else the runner does:
// the turn's verdict is the one a runner with adds off reaches. Work that
// falls due during a turn that made progress runs again at once, and a job
// whose step keeps failing is retried on its own spacing.
func TestWakeAddsOffFailingChangesNothingElse(t *testing.T) {
	run := func(failingWake bool) (int, int) {
		h := newHarness(t)
		if h.hooks == nil {
			t.Skip("statement failures are injected on SQLite")
		}
		h.addsOn = func() bool { return failingWake }
		if failingWake {
			h.failing("due_at>retry_at")
		}
		boom := errors.New("the step failed")
		bad := h.job(1, keep.Job{})
		a := h.job(2, keep.Job{})
		var lateJob keep.Job
		h.step = func(ctx context.Context, j keep.Job) Result {
			switch j.ID {
			case bad.ID:
				return Result{Err: boom}
			case a.ID:
				// Another node presses: a job due now that this turn's walk
				// has passed.
				tx := must(h.db.BeginTx(ctx, nil))
				defer tx.Rollback()
				in := h.other.WithTx(tx)
				k := must(in.Add(ctx, keep.Keep{TitleKey: core.MovieKey(50)}, reason))
				lateJob = must(in.AddJob(ctx, keep.Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: keep.JobAdd}))
				check(t, tx.Commit())
			}
			return Result{Verdict: Matched}
		}
		h.start()
		h.settle()
		return h.visited(lateJob.ID), h.visited(bad.ID)
	}
	// The job that fell due ran before the runner slept; the failing job
	// ran once and waits for its own retry.
	for _, failingWake := range []bool{false, true} {
		if late, bad := run(failingWake); late != 1 || bad != 1 {
			t.Fatalf("failing wake %t: the job that fell due ran %d times before the sleep, the failing job %d", failingWake, late, bad)
		}
	}
}

// An account change owes a new wake even after the term's first one
// succeeded: a job parked adds-off since then is woken by the change, not
// left to its wait.
func TestWakeAddsOffAfterAnEarlierWake(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	h.addsOn = func() bool { return true }
	h.rec = &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
		panic("unexpected account read")
	}}
	h.start()
	h.settle() // the term's wake ran and found nothing
	j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobAddsOff, WaitUntil: h.now().Add(6 * time.Hour)})
	if s := h.settle(); h.visited(j.ID) != 0 || s.wait != 6*time.Hour {
		t.Fatalf("woke without a change: %+v", s)
	}
	Runner{Store: h.s, Reconcile: h.rec}.AccountsChanged(ctx)
	h.settle()
	if h.visited(j.ID) != 1 {
		t.Fatalf("visited %d times after the change", h.visited(j.ID))
	}
}

// Leadership lost, or the term's context ended, by the time the owed wake
// writes ends the turn there: no account is read and no job is visited after
// it.
func TestWakeAddsOffEndsTurn(t *testing.T) {
	for _, name := range []string{"leadership lost", "context ended"} {
		t.Run(name, func(t *testing.T) {
			e := newTurnEnv(t)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			e.waitingAdd(1)
			e.clock.add(61 * time.Second)
			asked := 0
			e.w.owed = &owedWake{}
			e.w.addsOn = func() bool {
				asked++
				if name == "context ended" {
					stop()
				} else {
					must(e.db.ExecContext(t.Context(), `UPDATE cluster_leader SET epoch=2,node_id='b' WHERE id=1`))
				}
				return true
			}
			steps := 0
			v := e.w.turn(ctx, &e.started, func() Step {
				return stepFunc(func(context.Context, keep.Job) Result {
					steps++
					return Result{Verdict: AwaitingAdd}
				})
			})
			want := keep.ErrNotLeader
			if name == "context ended" {
				want = context.Canceled
			}
			if calls := e.fake.calls(); asked != 1 || !errors.Is(v.err, want) || v.again || len(calls) != 0 || steps != 0 || !e.w.owed.pending {
				t.Fatalf("asked %d, turn %+v, calls %q, %d steps, owed %+v", asked, v, calls, steps, e.w.owed)
			}
		})
	}
}
