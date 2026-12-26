package match

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A title stops with the rules that its last search went by, whenever they were changed: before
// that search, while it ran, or while the last try was on its way, for the end asks nobody any more.
func TestStopsWithTheRulesOfItsLastSearch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(searches int, running bool) bool // whether the rules are others from here on
		looks  bool                                  // at its last add while that is on its way
		silent bool                                  // no source answered the last search
		other  bool                                  // the title stopped by others than those of the end
	}{
		{"never", func(int, bool) bool { return false }, false, false, false},
		{"before the last search", func(n int, running bool) bool { return n == 2 && !running }, false, false, false},
		{"before a last search that no source answered", func(n int, running bool) bool { return n == 2 && !running }, false, true, true},
		{"while it runs", func(n int, running bool) bool { return n == 3 && running }, false, false, true},
		{"after it", func(n int, running bool) bool { return n == 3 && !running }, false, false, true},
		{"after it, and it looks once more", func(n int, running bool) bool { return n == 3 && !running }, true, false, true},
	} {
		w := tryIn(t, "stuck", 1, 14, 3)
		rules, searches := "1:a", 0
		profile := must(w.s.Store.Get(t.Context(), w.job.KeepID)).Profile
		w.s.Store.SetRules(func() map[string]string { return map[string]string{profile: rules} }, nil)
		if inventories := w.s.Inventories; tc.looks { // and its files are not there yet
			w.s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				all := inventories(ctx)
				for i := range all {
					all[i].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, debrid.ErrListIncomplete }
					now := all[i]
					all[i].Refresh = func(context.Context) debrid.KeepInventory { return now }
				}
				return all
			}
		}
		search := w.s.Search
		w.s.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
			if searches++; tc.change(searches, true) {
				rules = "1:b"
			}
			if searches < 3 || !tc.silent {
				core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
			}
			return search(ctx, title, as)
		}
		for turns := 0; w.job.Status != keep.JobFailed; turns++ {
			if searches > 3 || turns > 20 {
				t.Fatalf("%s: %d searches, %+v", tc.name, searches, w.job)
			}
			before := searches
			w.job, _ = turn(t, *w.s, w.job)
			if searches > before && tc.change(searches, false) {
				rules = "1:b"
			}
			if tc.looks && searches == 3 && w.job.Status == keep.JobParked {
				w.job, _ = turn(t, *w.s, w.job)
			}
			w.settles()
			if w.job.Status == keep.JobParked {
				if next := goesAt(t, *w.s, w.job); next.After(w.now) {
					w.now = next.Add(time.Second)
				}
			}
		}
		if w.job.Outcome != keep.JobExhausted || searches != 3 {
			t.Fatalf("%s: %d searches, %+v", tc.name, searches, w.job)
		}
		some, err := w.s.Store.OtherRules(t.Context(), must(w.s.Store.RulesToday(t.Context())))
		if err != nil || some != tc.other {
			t.Errorf("%s: %t, %v; want other rules %t", tc.name, some, err, tc.other)
		}
	}
}

// What a title gets without a search of its own says nothing about the rules it searched by: an
// offer of the feeds, though it says that a source answered, and a copy that is there already.
func TestOnlyASearchOfItsOwnHasItsRules(t *testing.T) {
	offer := func() (Sources, keep.Job) {
		s, j := tryFed(t, rankedRows(1)...)
		offered := s.Offered
		s.Offered = func(ctx context.Context, of *core.Title, as core.KeepAsker, r core.Release) ([]core.Release, error) {
			core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
			return offered(ctx, of, as, r)
		}
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, authorize(ctx, id, q))
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
		}
		return s, j
	}
	held := func() (Sources, keep.Job) {
		w := newPackShow(t, 8, 6)
		w.held()
		w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			t.Error("searched")
			return nil, nil
		}
		return w.Sources, leaseJob(t, w.Sources, w.job(4))
	}
	for way, begin := range map[string]func() (Sources, keep.Job){"an offer of the feeds": offer, "a copy that is there": held} {
		s, j := begin()
		profile := must(s.Store.Get(t.Context(), j.KeepID)).Profile
		s.Store.SetRules(func() map[string]string { return map[string]string{profile: "1:b"} }, nil)
		must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET rules='1:a' WHERE id=?`, j.ID))
		r := s.NewPass().Run(t.Context(), j)
		var rules string
		check(t, dbOf(s.Store).QueryRowContext(t.Context(), `SELECT rules FROM keep_jobs WHERE id=?`, j.ID).Scan(&rules))
		if rules != "1:a" || r.Err != nil || r.Publish == nil && r.Settle == nil {
			t.Errorf("%s: it has the rules %s after %+v", way, rules, r)
		}
		if r.Release != nil {
			r.Release()
		}
	}
}
