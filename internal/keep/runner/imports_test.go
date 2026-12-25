package runner

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// The leader reads and brings in an import beside the jobs, woken by the person alone,
// and the jobs of what it kept run at once. With Keep off nothing of it is done.
func TestImportLoop(t *testing.T) {
	h := newHarness(t)
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	svc, person := keep.Service{Store: h.s, ProfileFor: profile}, keep.Principal{ID: 1, Owner: true}
	h.imports = &Imports{Term: func(leader *keep.Store) *keep.Imports {
		return &keep.Imports{Store: leader, Forget: func() {}, Prepare: func(context.Context) {}, Profile: profile,
			Resolve: func(_ context.Context, _ bool, ids core.IDs) (core.RatingKey, error) {
				return core.MovieKey(ids.TMDB), nil
			},
			Read: func(_ context.Context, _ string, _ int, t keep.ImportTitle) (keep.ImportTitle, error) { return t, nil }}
	}}
	h.step = func(context.Context, keep.Job) Result { return Result{Verdict: NoRelease} }
	h.off.Store(true)
	h.start()
	h.idle()
	const films = 12
	var items []keep.ImportItem
	for n := range films {
		items = append(items, keep.ImportItem{Item: n + 1, ImportTitle: keep.ImportTitle{IDs: core.IDs{TMDB: int64(n + 1)}, Wanted: true}})
	}
	check(t, svc.BeginImport(t.Context(), person, "one", items))
	h.idle()
	if sum := must(svc.Import(t.Context(), person, "one")); sum.Read != 0 {
		t.Fatalf("read while off: %+v", sum)
	}
	h.off.Store(false)
	h.s.Changed(t.Context())
	until := func(what string, done func() bool) {
		t.Helper()
		for end := time.Now().Add(hang); !done(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("never " + what)
			}
		}
	}
	until("read", func() bool { return must(svc.Import(t.Context(), person, "one")).Ready })
	check(t, svc.ConfirmImport(t.Context(), person, "one", keep.ImportConfirm{}))
	until("brought in and searched for", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.visits) == films
	})
	h.stop()
	if n := h.keptOfScope("title"); n != films {
		t.Errorf("%d kept", n)
	}
}
