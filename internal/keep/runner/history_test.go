package runner

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// The runner tells of a step's search with its result, before what came of
// it. A result it could not store tells nothing.
func TestRunTellsTheSearch(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	w := worker{store: h.s, node: "a"}
	events := func(key core.RatingKey) (out []string) {
		for _, e := range must(keep.Service{Store: h.view}.TitleHistory(ctx, keep.Principal{ID: 1, Owner: true}, key)) {
			out = append(out, e.Event+" "+e.Result)
		}
		slices.Reverse(out)
		return out
	}
	for i, tc := range []struct {
		r    Result
		want []string
	}{
		{Result{Verdict: NoRelease, Search: &keep.HistorySearch{}}, []string{"searched no-release"}},
		{Result{Verdict: AwaitingAdd, Search: &keep.HistorySearch{}}, []string{"searched awaiting-add"}},
		{Result{Verdict: Matched, Search: &keep.HistorySearch{}}, []string{"searched matched"}},
		{Result{Verdict: Refused, Search: &keep.HistorySearch{}, Attempts: []keep.Attempt{{ReleaseID: "r", Outcome: "refused"}}}, []string{"searched waiting", "add-ended refused"}},
		{Result{Err: core.ErrSourceUnavailable}, nil},
		{Result{Verdict: Matched, Search: &keep.HistorySearch{}, Publish: func(context.Context, *keep.Store, keep.Job) error { return keep.ErrStale }}, nil},
	} {
		k := must(h.s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(i + 1))}, reason))
		j := must(w.advance(ctx, must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})), claim, Result{}))
		check(t, w.run(ctx, j, stepFunc(func(context.Context, keep.Job) Result { return tc.r }), nil, nil))
		if got := events(k.TitleKey); !slices.Equal(got[1:], tc.want) {
			t.Errorf("%d: %q, want %q", i, got[1:], tc.want)
		}
	}
}

// The history is walked on turns that run anyway: an hour into a term, then
// at most once a day. It arms no timer.
func TestPruneOnExistingTurns(t *testing.T) {
	h := newHarness(t)
	h.start()
	s := h.idle()
	pruned := func() (n int) {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, r := range h.reads {
			if r == "history" {
				n++
			}
		}
		return n
	}
	if n := pruned(); n != 0 {
		t.Fatalf("%d prunes at the start of a term", n)
	}
	wake := func() {
		check(t, h.c.Publish(t.Context(), Topic, nil))
		s = h.idle()
	}
	h.clock.add(pruneFirst)
	wake()
	h.clock.add(keep.HistoryPruneEvery - time.Minute)
	wake()
	if n := pruned(); n != 1 {
		t.Fatalf("%d prunes within a day", n)
	}
	h.clock.add(time.Minute)
	wake()
	wake()
	if n := pruned(); n != 2 {
		t.Fatalf("%d prunes after a day", n)
	}
	h.quiet(s)
}
