package runner

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A list with many films and shows is imported by the leader without a wake in
// between, in its order, and a film that a person presses meanwhile is searched
// for next. Then the loop sleeps until the list is read again.
func TestListsTurn(t *testing.T) {
	h := newHarness(t)
	l := h.library()
	const films = 100
	var in keep.ListReading
	in.Complete = true
	for n := int64(1); n <= films; n++ {
		in.Titles = append(in.Titles, core.MovieKey(n))
		if n%10 == 0 {
			l.episodes[core.ShowKey(n)] = []time.Time{longAgo}
			in.Titles = append(in.Titles, core.ShowKey(n))
		}
	}
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	h.lists = func(s *keep.Store) *keep.Lists {
		return &keep.Lists{Store: s, Profile: profile, Known: h.shows.Known, Read: func(context.Context, string) (keep.ListReading, error) { return in, nil }}
	}
	svc := keep.Service{Store: h.s, ProfileFor: profile}
	person := keep.Principal{ID: 2, Role: admins.Role{Permissions: []string{"sources.manage"}}}
	var mu sync.Mutex
	var order []int64
	most := 0
	h.step = func(ctx context.Context, j keep.Job) Result {
		mu.Lock()
		order = append(order, j.TitleKey.TMDB())
		done := len(order)
		mu.Unlock()
		if done == 30 {
			must(svc.Keep(ctx, person, core.MovieKey(1000)))
		}
		var kept int
		check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running')`).Scan(&kept))
		most = max(most, kept)
		return Result{Verdict: NoRelease}
	}
	h.start()
	h.idle()
	l.old.Store(true) // an older server is there: nothing is begun
	must(svc.SwitchOnList(t.Context(), person, keep.ListChoice{Source: "a:1"}))
	if s := h.settle(); len(order) != 0 || !s.armed || s.wait > 10*time.Minute {
		t.Fatalf("%d searched for beside an older server, sleeps %+v", len(order), s)
	} else {
		l.old.Store(false)
		h.elapse(s)
	}
	s := h.settle()
	mu.Lock()
	defer mu.Unlock()
	want := make([]int64, 0, films+1)
	for n := int64(1); n <= films; n++ {
		if want = append(want, n); n == 30 {
			want = append(want, 1000)
		}
	}
	if !slices.Equal(order, want) {
		t.Errorf("searched for %v", order)
	}
	if most > 21 {
		t.Errorf("%d jobs at a time", most)
	}
	var shows, episodes int
	check(t, h.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM keep_titles WHERE scope='show'),(SELECT COUNT(*) FROM keep_reasons WHERE reason='monitor')`).Scan(&shows, &episodes))
	if shows != films/10 || episodes != films/10 {
		t.Errorf("%d shows with %d episodes", shows, episodes)
	}
	if !s.armed || s.wait != time.Hour {
		t.Errorf("sleeps %+v", s)
	}
}

// Lists have their turn however often somebody does something: one piece of it when
// a wake has come already, and more when none has.
func TestListsTurnBesideWakes(t *testing.T) {
	h := newHarness(t)
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	in := keep.ListReading{Titles: []core.RatingKey{core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)}, Complete: true}
	svc := keep.Service{Store: h.s, ProfileFor: profile}
	must(svc.SwitchOnList(t.Context(), keep.Principal{ID: 1, Owner: true}, keep.ListChoice{Source: "a:1"}))
	w := worker{store: h.s, lists: &keep.Lists{Store: h.s, Profile: profile, Read: func(context.Context, string) (keep.ListReading, error) { return in, nil }}}
	woken := make(chan struct{})
	close(woken)
	for turn, want := range []int{1, 1} {
		if did, wait, err := w.listsTurn(t.Context(), woken); did != want || wait <= 0 || err != nil {
			t.Errorf("turn %d: %d pieces, again in %v, %v", turn, did, wait, err)
		}
	}
	if did, wait, err := w.listsTurn(t.Context(), make(chan struct{})); did != 2 || wait != time.Hour || err != nil {
		t.Errorf("without a wake: %d pieces, again in %v, %v", did, wait, err)
	}
}
