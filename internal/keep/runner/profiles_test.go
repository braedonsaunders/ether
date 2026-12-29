package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What a crash left between the settings and the database is made good before the first
// job, also while Keep is off, and what somebody writes late before the next one.
func TestProfilesMoveBeforeJobs(t *testing.T) {
	h := newHarness(t)
	h.off.Store(true)
	h.profiles = func() []keep.ProfileMove { return []keep.ProfileMove{{From: "HD", To: "Full HD", Renamed: true}} }
	profile := func(id int64) string { return must(h.view.Get(t.Context(), id)).Profile }
	seen := make(chan string, 8)
	h.step = func(ctx context.Context, j keep.Job) Result {
		seen <- profile(j.KeepID)
		return Result{Verdict: Matched}
	}
	kept := func(n int64) keep.Keep {
		return must(h.s.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(n), Profile: "HD"}, reason))
	}
	first := kept(1)
	must(h.s.AddJob(t.Context(), keep.Job{KeepID: first.ID, Kind: keep.JobAdd}))
	h.start()
	h.idle()
	if got := profile(first.ID); got != "Full HD" || len(seen) != 0 {
		t.Fatalf("with Keep off %q, %d jobs", got, len(seen))
	}
	h.off.Store(false)
	h.s.Changed(t.Context())
	h.settle()
	if got := <-seen; got != "Full HD" {
		t.Errorf("the job ran with %q", got)
	}
	late := kept(2)
	must(h.s.AddJob(t.Context(), keep.Job{KeepID: late.ID, Kind: keep.JobAdd}))
	if got := <-seen; got != "Full HD" {
		t.Errorf("the late one ran with %q", got)
	}
	h.settle()
}

// A job of a title whose profile this server does not know, or not yet, waits and tries
// again, however often: it does not fail and nothing counts against it.
func TestUnknownProfileWaits(t *testing.T) {
	h := newHarness(t)
	h.step = func(context.Context, keep.Job) Result { return Result{Err: errors.New("no such quality profile")} }
	j := h.job(1, keep.Job{})
	h.start()
	s := h.settle()
	for n := 1; n <= 6; n++ {
		got := must(h.view.Job(t.Context(), j.ID))
		if h.visited(j.ID) != n || got.Status != keep.JobParked || got.Outcome == keep.JobExhausted || got.Adds != 0 || len(got.Attempts) != 0 || !got.WaitUntil.After(h.now()) || got.WaitUntil.After(h.now().Add(25*time.Hour)) {
			t.Fatalf("after %d tries (%d): %+v", n, h.visited(j.ID), got)
		}
		h.elapse(s)
		s = h.settle()
	}
}
