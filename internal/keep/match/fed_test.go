package match

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// tryFed is execution with a job that was to search in six hours, and tries these
// rows of the feeds now. Whoever searches fails the test.
func tryFed(t *testing.T, rows ...core.Release) (Sources, keep.Job) {
	t.Helper()
	s, j := execution(t)
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		t.Error("searched")
		return nil, nil
	}
	s.Offered = func(_ context.Context, of *core.Title, _ string, r core.Release) ([]core.Release, error) {
		if of.Key != episode.Key || r.Target == nil || r.Target.Episode != 2 {
			t.Errorf("%v is offered %+v", of.Key, r)
		}
		return []core.Release{r}, nil
	}
	was := j
	was.Outcome, was.WaitUntil = keep.JobNoRelease, executionTime.Add(6*time.Hour)
	j.ResumeRelease = fedRecord(was, rows...)
	return s, must(s.Store.UpdateJob(t.Context(), j))
}

// An episode that a person keeps gets what the feeds brought, also out of a pack,
// with the file that the row was judged for. The torrent is not cached: its files are
// selected later, by the job, which looks for a copy first. No source is asked in all
// of that.
func TestEpisodeFromTheFeeds(t *testing.T) {
	rows := rankedRows(2)
	s, j := tryFed(t, rows...)
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		check(t, q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "mine", FileIDs: []string{"1"}}))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepInterrupted, ItemID: "mine", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	j, _ = turn(t, s, j)
	open := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))
	if len(open) != 1 || open[0].ReleaseID != rows[0].ID || !strings.Contains(open[0].Target, `"episode":2`) {
		t.Fatalf("open %+v", open)
	}
	j = proveSelectionNeeded(t, s, j)
	a := s.Inventories(t.Context())[0]
	state := debrid.ObservedAwaitSelection
	a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file(member)}, nil
	}
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		a.Items = map[string][]debrid.KeepItem{rows[0].InfoHash: {{ID: "mine", State: state}}}
		return []debrid.KeepInventory{a}
	}
	selected := 0
	s.ResumeSelection = func(ctx context.Context, _ string, q debrid.KeepResume) error {
		selected++
		return q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "mine", FileIDs: []string{"1"}})
	}
	if _, fed := j.Fed(); !fed {
		t.Error("with its add open it would search next")
	}
	if r := s.NewPass().Run(t.Context(), j); selected != 1 || r.Verdict != runner.Downloading || r.Err != nil {
		t.Fatalf("%d selections, %+v", selected, r)
	}
	// A reading saw the download, and it is there by now.
	must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_dispatches SET state=?`, keep.DispatchPending))
	state = debrid.ObservedFinished
	s.Claim = func(_ context.Context, id, install, _, _, _ string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{ClaimID: id, InstallID: install, ItemID: "mine", State: "acked", Lane: "keep-add", Origin: "created", Proof: "strong"}, true, nil
	}
	if j = settle(t, s, j, s.NewPass().Run(t.Context(), j)); j.Status != keep.JobDone || bound(t, s, j) != rows[0].ID {
		t.Errorf("once it is there: %+v", j)
	}
}

// A pack whose file for the episode is another show's, as an account has it already,
// is nothing for the title: it is sent to no other account either.
func TestFedPackWithAnothersFile(t *testing.T) {
	for name, bad := range map[string]bool{"Signal.S01E02.mkv": false, "Harbour.Lights.S01E02.mkv": true} {
		s, j := tryFed(t, rankedRows(1)...)
		h := newHousehold(t, &s, "one", "two")
		h.items = map[string]map[string][]debrid.KeepItem{"two": {rankedHash(0): {{ID: "item", State: debrid.ObservedFinished}}}}
		read := s.Inventories
		s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			accounts := read(ctx)
			accounts[1].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file("Signal.S01E01.mkv"), file(name)}, nil
			}
			return accounts
		}
		if j, _ = turn(t, s, j); (j.Status == keep.JobDone) == bad || len(h.sent) != 0 || bad && j.Attempts[0].Outcome != keep.WrongFile {
			t.Errorf("%s: %+v, sent to %v", name, j, h.sent)
		}
	}
}

// With no room anywhere the title waits as before, and its own search gets it an
// NZB at its time. So it does when the tenth add was one of these.
func TestFedLeavesTheSearch(t *testing.T) {
	for _, adds := range []int{0, keep.MaxAdds - 1} {
		s, j := tryFed(t, torrentRow(0, 1080))
		n := usenet(t, &s, nil)
		sent := 0
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, authorize(ctx, id, q))
			if sent++; adds > 0 {
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, nil
			}
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
		}
		j.Adds = adds
		j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j)))
		if _, fed := j.Fed(); fed || j.Outcome != keep.JobNoRelease || !j.WaitUntil.Equal(executionTime.Add(6*time.Hour)) || sent != 1 || len(n.fetched) != 0 {
			t.Fatalf("after %d adds: %+v, %d sent", adds, j, sent)
		}
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(6 * time.Hour), nil })
		s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
			return []core.Release{torrentRow(0, 1080), nzbRow("a", 1080)}, nil
		}
		if j = follow(t, s, j); j.Status != keep.JobDone || bound(t, s, j) != "a" || !slices.Equal(n.fetched, []string{"a"}) {
			t.Errorf("after %d adds its search ends with %+v, fetched %v", adds, j, n.fetched)
		}
	}
}

// Without NZBs the tenth add ends the job, as any other's.
func TestFedTenthAdd(t *testing.T) {
	s, j := tryFed(t, rankedRows(2)...)
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, nil
	}
	j.Adds = keep.MaxAdds - 1
	if j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j))); j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || j.Adds != keep.MaxAdds {
		t.Errorf("%+v", j)
	}
}

// So does a refusal of the tenth beside an account that is full: its adds are counted
// anew from there, as in any wait for room.
func TestFedTenthNoBesideAFullAccount(t *testing.T) {
	s, j := tryFed(t, rankedRows(1)...)
	h := newHousehold(t, &s, "one", "two")
	h.known("one", h.now.Add(fullFor))
	h.answer["two"] = says(true, debrid.ErrAddRefused)
	j.Adds = keep.MaxAdds - 1
	j, _ = turn(t, s, must(s.Store.UpdateJob(t.Context(), j)))
	if _, fed := j.Fed(); fed || j.Adds != 0 || j.Outcome != keep.JobNoRelease || !j.WaitUntil.Equal(executionTime.Add(6*time.Hour)) || len(h.sent) != 1 {
		t.Errorf("%+v, sent %v", j, h.sent)
	}
}

// An add of the feeds that a reading of the account sees end later, or finds nothing
// of, ends the try: the title searches when it would have, not at once.
func TestFedAddEndsLater(t *testing.T) {
	for name, item := range map[string]keep.ItemState{"failed": keep.ItemFailed, "never there": keep.ItemAbsent} {
		s, j := tryFed(t, rankedRows(2)...)
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, authorize(ctx, id, q))
			return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
		}
		j, _ = turn(t, s, j)
		open := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))
		if len(open) != 1 || j.Outcome != keep.JobDownloading {
			t.Fatalf("%s: %+v, open %+v", name, j, open)
		}
		at := executionTime.Add(keep.DispatchReadAfter + time.Hour)
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
		in := keep.Settlement{DispatchID: open[0].ID, Reading: keep.Reading{State: keep.ReadLookup, At: at, Item: item}}
		if item != keep.ItemAbsent {
			in.Reading.ItemID = open[0].ItemID
		}
		if out := must(s.Store.SettleDispatch(t.Context(), keep.Settler{Node: "node"}, in, runner.Continuation(runner.Result{}))); out.Decision.Action != keep.DispatchClose {
			t.Fatalf("%s: %+v", name, out)
		}
		j = must(s.Store.Job(t.Context(), j.ID))
		if _, fed := j.Fed(); fed || j.Status != keep.JobParked || j.Outcome != keep.JobNoRelease || !j.WaitUntil.Equal(executionTime.Add(6*time.Hour)) || !j.RetryAt.IsZero() {
			t.Errorf("%s: %+v", name, j)
		}
	}
}

// So is a film whose file says that it is from a cinema, whatever its torrent says.
// Its own add ends as one with a wrong file does, and the title waits on.
func TestFedFilmWithACinemasFile(t *testing.T) {
	for name, bad := range map[string]bool{"Paper.Harbour.2025.1080p.WEB-DL.mkv": false, "Paper.Harbour.2025.HDCAM.mkv": true, "paper harbour ts 1080p.mkv": true, "Paper.Harbour.2025.1080p.WEB-DL.ts": false} {
		w := newFilmRun(t)
		film := filmIn(executionTime.Add(-60*day), executionTime.Add(10*day))
		w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
		row := filmRows()[1]
		row.PubDate = executionTime
		w.Offered = func(_ context.Context, _ *core.Title, _ string, r core.Release) ([]core.Release, error) {
			return []core.Release{r}, nil
		}
		w.answer = func(debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
		}
		read := w.Inventories
		w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
			a := read(ctx)[0]
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file(name)}, nil
			}
			return []debrid.KeepInventory{a}
		}
		before := w.look(0)
		w.offers(row)
		w.look(time.Minute)
		j := w.look(10 * time.Minute) // it is there by now
		if len(w.sent) != 1 || (j.Status == keep.JobDone) == bad {
			t.Errorf("%s: sent %v, %+v", name, w.sent, j)
		}
		if bad && (!keep.Spent(j.Attempts, row.ID, row.InfoHash) || j.Outcome != keep.JobUnreleased || !j.WaitUntil.Equal(before.WaitUntil)) {
			t.Errorf("%s: then %+v", name, j)
		}
	}
}
