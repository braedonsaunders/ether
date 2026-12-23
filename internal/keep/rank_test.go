package keep

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// byList is the reason of a list.
var byList = Reason{Reason: "list", Source: "5"}

func (s *Store) rankNow(t *testing.T, j Job) (rank int, due bool) {
	t.Helper()
	at := must(s.DatabaseTime(t.Context()))
	check(t, s.db.QueryRowContext(t.Context(), `SELECT rank,CASE WHEN due_at<=? THEN 1 ELSE 0 END FROM keep_jobs WHERE id=?`, ms(at), j.ID).Scan(&rank, &due))
	return rank, due
}

func TestNoReleaseWait(t *testing.T) {
	since := testEpoch
	for _, c := range []struct {
		lists       bool
		since       time.Time
		after, want time.Duration
	}{
		{false, since, 0, 6 * time.Hour},
		{false, since, 1000 * time.Hour, 6 * time.Hour},
		{true, time.Time{}, 0, 6 * time.Hour},
		{true, since, 0, 6 * time.Hour},
		{true, since, 6*time.Hour + time.Minute, 12 * time.Hour},
		{true, since, 18*time.Hour + time.Minute, 24 * time.Hour},
		{true, since, 42*time.Hour + time.Minute, 48 * time.Hour},
		{true, since, 90*time.Hour + time.Minute, 72 * time.Hour},
		{true, since, 10000 * time.Hour, 72 * time.Hour},
	} {
		if got := NoReleaseWait(c.lists, c.since, since.Add(c.after)); got != c.want {
			t.Errorf("lists %v, %v after the first: %v, want %v", c.lists, c.after, got, c.want)
		}
	}
}

// The rank of a title's job is that of its reasons after every way they change.
func TestRankFollowsReasons(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	want := func(what string, j Job, rank int, due bool) {
		t.Helper()
		if r, d := s.rankNow(t, j); r != rank || d != due {
			t.Errorf("%s: rank %d, due %v; want %d, %v", what, r, d, rank, due)
		}
	}
	// rest leaves the job waiting for its next search.
	rest := func(j Job) {
		t.Helper()
		j = must(s.Job(ctx, j.ID))
		j.Status, j.Outcome, j.WaitUntil, j.WaitingSince = JobParked, JobNoRelease, testEpoch.Add(24*time.Hour), testEpoch
		must(s.UpdateJob(ctx, j))
	}
	svc := wishes(s)
	one, two := actor(1, "sources.manage"), actor(2, "sources.manage")

	film := core.MovieKey(3)
	k := must(s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, byList, "b"))
	j := must(s.Jobs(ctx, k.ID))[0]
	want("a list's film", j, 1, true)
	if n := s.AddStatus().Presses; n != 0 {
		t.Errorf("%d presses, but nobody pressed", n)
	}
	rest(j)
	woken := 0
	defer s.OnChange(func(context.Context) { woken++ })()
	must(svc.Keep(ctx, one, film))
	want("a press on it", j, 0, true)
	if woken != 1 {
		t.Errorf("the press woke the leader %d times", woken)
	}
	if got := must(s.Job(ctx, j.ID)); !got.WaitingSince.IsZero() || got.Outcome != JobNoRelease {
		t.Errorf("the job after the press: %+v", got)
	}
	must(svc.Keep(ctx, two, film))
	must(svc.Unkeep(ctx, one, k.ID))
	want("another person still", j, 0, true)
	must(svc.Unkeep(ctx, two, k.ID))
	want("nobody but the list", j, 1, true)
	must(s.Add(ctx, k, Reason{Reason: "request", Source: "7"}))
	want("a request", j, 0, true)
	must(s.RemoveReason(ctx, k.ID, Reason{Reason: "request", Source: "7"}))
	must(s.Add(ctx, k, Reason{Reason: "list", Source: "6"}))
	want("two lists", j, 1, true)
	must(s.SupersedeJob(ctx, must(s.Job(ctx, j.ID)), JobRetry))
	want("a new job", activeJobs(t, s, k)[0], 1, true)

	// What puts a lost copy back goes behind people, whoever wants the title.
	lost := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(5), Profile: "HD"}, Reason{Reason: "owner"}))
	back := must(s.AddJob(ctx, Job{KeepID: lost.ID, Kind: JobPutBack}))
	want("a repair for a person", back, 1, true)
	must(s.Add(ctx, lost, Reason{Reason: "request", Source: "7"}))
	must(s.RemoveReason(ctx, lost.ID, Reason{Reason: "request", Source: "7"}))
	want("and after a change of reasons", back, 1, true)

	// What an open wait is about is not hurried.
	other := must(s.add(ctx, Keep{TitleKey: core.MovieKey(4), Profile: "HD"}, byList, "b"))
	full := must(s.Jobs(ctx, other.ID))[0]
	full.Status, full.Outcome, full.WaitUntil = JobParked, JobWaiting, testEpoch.Add(time.Hour)
	full = must(s.UpdateJob(ctx, full))
	must(svc.Keep(ctx, one, other.TitleKey))
	want("a wait for an account", full, 0, false)
	if must(s.Job(ctx, full.ID)).Revision != full.Revision {
		t.Error("its job is another one now")
	}

	// An episode is as urgent as the shows that keep it.
	show := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow, Profile: "4K"}, byList))
	e := byShow(t, s, show, 1)
	ej := must(s.AddJob(ctx, Job{KeepID: e.ID, Kind: JobAdd}))
	want("an episode of a list's show", ej, 1, true)
	rest(ej)
	woken = 0
	must(s.Add(ctx, Keep{TitleKey: show.TitleKey, Scope: ScopeShow, Profile: "4K"}, owner))
	want("a press on the show", ej, 0, true)
	if woken == 0 {
		t.Error("the press on the show woke nobody")
	}
	must(s.RemoveReason(ctx, show.ID, owner))
	want("the show without the person", ej, 1, true)

	// A pass that adds the show to what is kept, or takes it away.
	w := newShowWorld(t, Policy{All: true}, 2)
	e1 := must(w.s.add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, byList, "b"))
	j1 := must(w.s.Jobs(ctx, e1.ID))[0]
	if r, _ := w.s.rankNow(t, j1); r != 1 {
		t.Error("before the pass", r)
	}
	w.pass(20)
	if r, _ := w.s.rankNow(t, j1); r != 0 {
		t.Error("the show of a person keeps it too, but rank", r)
	}
	w.stop()
	w.pass(20)
	if r, _ := w.s.rankNow(t, j1); r != 1 {
		t.Error("the show let go of it, but rank", r)
	}
}

// All jobs of people come before those of lists, and one that a person adds in
// the middle of these is next.
func TestPeopleBeforeLists(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	svc := wishes(s)
	one := actor(1, "sources.manage")
	list := func(n int64) int64 {
		k := must(s.add(ctx, Keep{TitleKey: core.MovieKey(n), Profile: "HD"}, byList, "b"))
		return k.ID
	}
	var lists []int64
	for n := range int64(70) { // more than a page
		lists = append(lists, list(100+n))
	}
	first := must(svc.Keep(ctx, one, core.MovieKey(1)))
	later := must(svc.Keep(ctx, one, core.MovieKey(2)))
	lj := must(s.Jobs(ctx, later.ID))[0]
	lj.Status, lj.Outcome, lj.WaitUntil = JobParked, JobWaiting, testEpoch.Add(time.Minute)
	must(s.UpdateJob(ctx, lj))
	var got []int64
	var pressed Keep
	must(s.WalkDueJobs(ctx, 8, func(j Job) error {
		got = append(got, j.KeepID)
		switch len(got) {
		case 3: // while the second film of the lists is searched for
			pressed = must(svc.Keep(ctx, one, core.MovieKey(3)))
			must(svc.Keep(ctx, one, core.MovieKey(169))) // the last one of the list
			must(svc.Keep(ctx, one, core.MovieKey(104))) // one of the page that is under way
			clock.db = clock.db.Add(2 * time.Minute)
		}
		return nil // everything stays due
	}))
	want := []int64{first.ID, lists[0], lists[1], lists[4], lists[69], pressed.ID, later.ID}
	want = append(append(want, lists[2:4]...), lists[5:69]...)
	if !slices.Equal(got, want) {
		t.Errorf("visited %v\nwant    %v", got, want)
	}
}
