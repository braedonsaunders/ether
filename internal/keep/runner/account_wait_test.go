package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Crossing the flag deadline during a provider cooldown changes only
// what the page says. A handoff must preserve both deadlines.
func TestAccountWaitLeader(t *testing.T) {
	for _, tc := range []struct {
		name       string
		age, delay time.Duration
	}{
		{"recent", time.Hour, 6 * time.Hour}, {"old", 15 * 24 * time.Hour, 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			start := h.now()
			retry := start.Add(48 * time.Hour)
			h.step = func(_ context.Context, j keep.Job) Result {
				if j.Outcome == keep.JobWaitedTooLong {
					return Result{Verdict: Matched}
				}
				return Result{WaitAccountFP: "a", ReleaseDate: start.Add(-tc.age), Err: &core.SourceCooldownError{Until: retry, Cause: core.ErrDownloadPaused}}
			}
			j := h.job(1, keep.Job{Reason: keep.ReasonPicked, ResumeRelease: pick})
			h.start()
			first := h.settle()
			if first.wait != tc.delay {
				t.Fatal(first)
			}
			h.c.cycle(t)
			if next := h.settle(); !next.deadline.Equal(first.deadline) {
				t.Fatal(next)
			}
			h.elapse(first)
			next := h.settle()
			got := must(h.view.Job(ctx, j.ID))
			if !next.deadline.Equal(retry) || got.Outcome != keep.JobWaitedTooLong || got.Reason != keep.ReasonPicked || got.ResumeRelease != pick || h.visited(j.ID) != 1 || h.dueAt(j.ID).Int64 != retry.UnixMilli() {
				t.Fatal(next, got)
			}
			h.elapse(next)
			h.quiet(h.idle())
			got = must(h.view.Job(ctx, j.ID))
			if got.Status != keep.JobDone || !got.FlagAt.IsZero() || got.WaitAccountFP != "" {
				t.Fatal(got)
			}
		})
	}
}

func TestAccountWaitChanges(t *testing.T) {
	start := time.Unix(1900000000, 0)
	first := resolve(keep.Job{}, event{now: start, result: Result{WaitAccountFP: "a", ReleaseDate: start.Add(-14 * 24 * time.Hour)}})
	now := start.Add(6 * time.Hour)
	for _, tc := range []struct {
		name string
		r    Result
		want keep.JobOutcome
		flag time.Time
	}{
		{"same account", Result{WaitAccountFP: "a"}, keep.JobWaitedTooLong, now},
		{"same account via another entry", Result{WaitProviderID: "second", WaitAccountFP: "a"}, keep.JobWaitedTooLong, now},
		{"new account", Result{WaitAccountFP: "b"}, keep.JobWaiting, now.Add(24 * time.Hour)},
		{"slot", Result{Err: core.ErrWaitingForSlot}, keep.JobWaiting, time.Time{}},
		{"release", Result{Verdict: NoRelease}, keep.JobNoRelease, time.Time{}},
		{"matched", Result{Verdict: Matched}, keep.JobNone, time.Time{}},
		{"transport", Result{Verdict: AccountUnreadable}, keep.JobWaiting, time.Time{}},
	} {
		got := resolve(first, event{now: now, result: tc.r})
		if got.Outcome != tc.want || !got.FlagAt.Equal(tc.flag) || got.WaitAccountFP != tc.r.WaitAccountFP || got.WaitProviderID != tc.r.WaitProviderID {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

func TestAccountWaitPage(t *testing.T) {
	h := newHarness(t)
	start := h.now()
	retry := start.Add(2 * 24 * time.Hour)
	for i := 1; i <= 65; i++ {
		h.job(int64(i), keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitAccountFP: "a", FlagAt: start, WaitUntil: retry})
	}
	h.step = func(context.Context, keep.Job) Result {
		t.Error("claimed before cooldown ended")
		return Result{Verdict: Matched}
	}
	h.start()
	if next := h.settle(); !next.deadline.Equal(retry) {
		t.Fatal(next)
	}
	var count int
	check(t, h.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM keep_jobs WHERE outcome='waited-too-long' AND due_at=?", retry.UnixMilli()).Scan(&count))
	if count != 65 {
		t.Fatal(count)
	}
}

func TestAccountWaitPriority(t *testing.T) {
	for _, tc := range []struct {
		name  string
		waits int
	}{
		{"before walk", 65}, {"refused", 449}, {"stale", 64}, {"store failure", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if h.hooks == nil && tc.name != "before walk" {
				t.Skip("SQLite trigger")
			}
			ctx := t.Context()
			start := h.now()
			for i := 1; i <= tc.waits; i++ {
				h.job(int64(i), keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitAccountFP: "a", FlagAt: start, WaitUntil: start.Add(48 * time.Hour)})
			}
			count := func() int {
				var n int
				check(t, h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM keep_jobs WHERE outcome='waited-too-long'").Scan(&n))
				return n
			}
			if tc.name == "stale" {
				must(h.db.ExecContext(ctx, `CREATE TRIGGER swap_wait AFTER UPDATE ON keep_jobs WHEN NEW.id=1 BEGIN UPDATE keep_jobs SET revision=revision+1,status='cancelled',flag_at=NULL,due_at=NULL WHERE id=2; END`))
				if _, err := h.s.FlagAccountWaits(ctx, start); err != nil || count() != 63 {
					t.Fatal(err, count())
				}
				return
			}
			j := h.job(500, keep.Job{})
			if tc.name == "store failure" {
				refuse(t, h, j)
				h.failing("AND flag_at<=")
				w := worker{store: h.s, node: "a"}
				v := w.turn(ctx, new(bool), func() Step { return stepFunc(h.step) })
				if v.err == nil || v.left || errors.Is(v.err, errLeft) {
					t.Fatal(v)
				}
				return
			}
			if tc.name == "refused" {
				refuse(t, h, j)
			}
			h.step = func(context.Context, keep.Job) Result {
				if got := count(); got != tc.waits {
					t.Errorf("walk before flags: %d", got)
				}
				return Result{Verdict: Matched}
			}
			h.start()
			h.settle()
			if got := count(); got != tc.waits {
				t.Fatal("first sleep with flags left", got)
			}
		})
	}
}

// An edit of the accounts has the full ones asked anew and wakes who waits, once.
// One that a server heard of before it led was seen to by the leader of then.
func TestAccountsEditedOnce(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	start := h.now()
	h.rec = &Reconcile{Credentials: func() map[string]string { return map[string]string{"p": "cred"} }, Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
		panic("unexpected account read")
	}}
	wait := core.SourceCooldownError{Until: start.Add(6 * time.Hour), Cause: core.ErrDownloadLimit}
	h.step = func(context.Context, keep.Job) Result {
		return Result{WaitProviderID: "p", WaitAccountFP: "a", Err: &wait}
	}
	full := func() (n int) {
		check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_account_full`).Scan(&n))
		return n
	}
	if _, err := h.db.ExecContext(ctx, `INSERT INTO keep_account_full(credential_fp,until) VALUES('cred',?)`, wait.Until.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	j := h.job(1, keep.Job{Status: keep.JobParked, Outcome: keep.JobWaiting, WaitProviderID: "p", WaitAccountFP: "a", FlagAt: start.Add(24 * time.Hour), WaitUntil: wait.Until})
	r := Runner{Store: h.s, Reconcile: h.rec}
	r.AccountsChanged(ctx)
	h.start()
	if h.settle(); full() != 1 || h.visited(j.ID) != 0 {
		t.Fatalf("an old edit: %d full, looked at %d times", full(), h.visited(j.ID))
	}
	r.AccountsChanged(ctx)
	if h.settle(); full() != 0 || h.visited(j.ID) != 1 {
		t.Fatalf("an edit: %d full, looked at %d times", full(), h.visited(j.ID))
	}
	if got := must(h.view.Job(ctx, j.ID)); !got.FlagAt.Equal(start.Add(24*time.Hour)) || !got.WaitUntil.Equal(wait.Until) {
		t.Errorf("%+v", got)
	}
}
