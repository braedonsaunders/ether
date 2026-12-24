package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// showLibrary is a catalogue of shows with one season each, and whether the
// other servers know kept shows.
type showLibrary struct {
	mu       sync.Mutex
	episodes map[core.RatingKey][]time.Time // when each airs
	failing  map[core.RatingKey]error
	read     []core.RatingKey
	onRead   func(core.RatingKey)
	old      atomic.Bool // an older server is there
	asked    atomic.Int32
}

func (h *harness) library() *showLibrary {
	l := &showLibrary{episodes: map[core.RatingKey][]time.Time{}, failing: map[core.RatingKey]error{}}
	h.shows = &Shows{Episodes: l.list, Known: func(context.Context) (bool, error) {
		l.asked.Add(1)
		return !l.old.Load(), nil
	}}
	return l
}

func (l *showLibrary) list(_ context.Context, show core.RatingKey) (core.EpisodeList, error) {
	l.mu.Lock()
	l.read = append(l.read, show)
	f := l.onRead
	l.mu.Unlock()
	if f != nil {
		f(show)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.failing[show]; err != nil {
		return core.EpisodeList{}, err
	}
	out := core.EpisodeList{Show: show, Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: len(l.episodes[show]), Whole: true}}}
	for i, at := range l.episodes[show] {
		out.Episodes = append(out.Episodes, core.ListedEpisode{Key: core.EpisodeKey(show.TMDB(), 1, i+1), Season: 1, Episode: i + 1, AirDate: at})
	}
	return out, nil
}

func (l *showLibrary) reads() []core.RatingKey {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.read)
}

// show puts a show into the catalogue and keeps it, as a press does.
func (h *harness) show(l *showLibrary, n int64, airs ...time.Time) keep.Keep {
	h.t.Helper()
	l.mu.Lock()
	l.episodes[core.ShowKey(n)] = airs
	l.mu.Unlock()
	return must(h.s.Add(h.t.Context(), keep.Keep{TitleKey: core.ShowKey(n), Scope: keep.ScopeShow, Profile: "HD"}, reason))
}

// keptOf is how many episodes are kept for a show.
func (h *harness) keptOf(show keep.Keep) (n int) {
	h.t.Helper()
	check(h.t, h.db.QueryRowContext(h.t.Context(), `SELECT COUNT(*) FROM keep_reasons WHERE reason='monitor' AND source=?`, fmt.Sprint(show.ID)).Scan(&n))
	return n
}

var longAgo = epoch.AddDate(-1, 0, 0)

// A press is followed at once, an episode when it airs, and a show at the
// latest a day after its last look. A stop is followed too, and then nothing
// is left to wake for.
func TestShowsAreLookedAt(t *testing.T) {
	h := newHarness(t)
	l := h.library()
	h.start()
	h.idle()
	show := h.show(l, 1, longAgo, longAgo, epoch.Add(3*time.Hour))
	s := h.settle()
	if n := h.keptOf(show); n != 2 || !s.armed || s.wait != 3*time.Hour {
		t.Fatalf("%d kept, sleeps %+v", n, s)
	}
	h.elapse(s)
	if s = h.settle(); h.keptOf(show) != 3 || !s.armed || s.wait != 24*time.Hour {
		t.Fatalf("%d kept, sleeps %+v", h.keptOf(show), s)
	}
	h.elapse(s)
	if s = h.settle(); len(l.reads()) != 3 || s.wait != 24*time.Hour {
		t.Fatalf("read %v, sleeps %+v", l.reads(), s)
	}
	must(h.s.RemoveReason(t.Context(), show.ID, reason))
	h.idle()
	if left := must(h.view.List(t.Context())); len(left) != 0 {
		t.Fatalf("left %+v", left)
	}
}

// Jobs come before shows: those that are due in a turn, and one that is
// pressed while shows are looked at, before the next show.
func TestPressedTitleBeforeShows(t *testing.T) {
	h := newHarness(t)
	l := h.library()
	var mu sync.Mutex
	var order []string
	say := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, what)
	}
	h.step = func(_ context.Context, j keep.Job) Result {
		say(fmt.Sprint("film ", j.TitleKey.TMDB()))
		if j.TitleKey.TMDB() == 1 {
			h.job(3, keep.Job{}) // while the turn's jobs run
		}
		return Result{Verdict: Matched}
	}
	l.onRead = func(show core.RatingKey) {
		say(fmt.Sprint("show ", show.TMDB()))
		if show.TMDB() == 1 {
			h.job(2, keep.Job{})
		}
	}
	for n := int64(1); n <= 3; n++ {
		h.show(l, n, longAgo)
	}
	h.job(1, keep.Job{})
	h.start()
	h.settle()
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(order, ", "); got != "film 1, film 3, show 1, film 2, show 2, show 3" {
		t.Fatal(got)
	}
}

// More shows than a turn takes, one of them with more episodes than its pages,
// are all done before the loop sleeps.
func TestManyShowsAtOnce(t *testing.T) {
	h := newHarness(t)
	l := h.library()
	long := make([]time.Time, 64*(showPages+2))
	for i := range long {
		long[i] = longAgo
	}
	shows := []keep.Keep{h.show(l, 1, long...)}
	for n := int64(2); n <= showsATurn+5; n++ {
		shows = append(shows, h.show(l, n, longAgo))
	}
	h.start()
	if s := h.settle(); s.wait != 24*time.Hour {
		t.Fatalf("sleeps %+v", s)
	}
	for i, show := range shows {
		want := 1
		if i == 0 {
			want = len(long)
		}
		if n := h.keptOf(show); n != want {
			t.Errorf("show %d: %d kept, want %d", i+1, n, want)
		}
	}
}

// A show that cannot be read or written is put off and holds up none of the
// others, however often it fails. Only for one that cannot even be put off is
// the turn retried.
func TestOneShowFails(t *testing.T) {
	h := newHarness(t)
	l := h.library()
	unread := h.show(l, 1, longAgo)
	l.failing[unread.TitleKey] = errors.New("no answer")
	fine := h.show(l, 2, longAgo)
	h.start()
	if s := h.settle(); h.keptOf(unread) != 0 || h.keptOf(fine) != 1 || !s.armed || s.wait != 10*time.Minute || s.deadline.IsZero() {
		t.Fatalf("kept %d and %d, sleeps %+v", h.keptOf(unread), h.keptOf(fine), s)
	}
	h.quiet(sleep{reads: len(h.reads), queries: h.count()})

	if os.Getenv(store.TestPostgresEnv) != "" {
		return // the trigger below is written for SQLite
	}
	h = newHarness(t)
	l = h.library()
	broken := h.show(l, 1, longAgo)
	must(h.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER broken BEFORE INSERT ON keep_members WHEN NEW.show_id=%d BEGIN SELECT RAISE(ABORT,'injected'); END`, broken.ID)))
	fine = h.show(l, 2, longAgo)
	h.start()
	s := h.settle()
	if h.keptOf(broken) != 0 || h.keptOf(fine) != 1 || !s.armed || s.wait != keep.ShowRetry {
		t.Fatalf("kept %d and %d, sleeps %+v", h.keptOf(broken), h.keptOf(fine), s)
	}
	for range 9 { // more often than a failing turn is tried again
		h.elapse(s)
		if s = h.settle(); !s.armed || s.wait != keep.ShowRetry {
			t.Fatalf("sleeps %+v", s)
		}
	}
	late := h.show(l, 3, longAgo)
	if s = h.settle(); h.keptOf(late) != 1 {
		t.Fatalf("%d kept beside it", h.keptOf(late))
	}
	must(h.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER stuck BEFORE UPDATE OF look_at ON keep_titles WHEN NEW.id=%d BEGIN SELECT RAISE(ABORT,'injected'); END`, broken.ID)))
	last := h.show(l, 4, longAgo)
	h.settle()
	h.clock.add(keep.ShowRetry)
	h.s.Changed(t.Context())
	if s = h.settle(); h.keptOf(last) != 1 || !s.armed || s.wait != retryFirst {
		t.Fatalf("%d kept beside it, sleeps %+v", h.keptOf(last), s)
	}
	must(h.db.ExecContext(t.Context(), `DROP TRIGGER stuck`))
	must(h.db.ExecContext(t.Context(), `DROP TRIGGER broken`))
	h.elapse(s)
	if s = h.settle(); h.keptOf(broken) != 1 || s.wait < time.Hour {
		t.Fatalf("kept %d, sleeps %+v", h.keptOf(broken), s)
	}
}

// While a server that does not know shows is there none is looked at, and
// nothing is lost: it goes on when that one says that it leaves, or at a check
// if it says nothing. What it ended without its episodes is cleared up then.
func TestShowsWaitForOlderServer(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	l := h.library()
	first := h.show(l, 1, longAgo, longAgo)
	h.start()
	h.settle()

	l.old.Store(true)
	second := h.show(l, 2, longAgo)
	s := h.settle()
	if h.keptOf(second) != 0 || !s.armed || s.wait != showsBlockedCheck {
		t.Fatalf("%d kept, sleeps %+v", h.keptOf(second), s)
	}
	must(h.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, first.ID)) // as that server ends a show
	asked := l.asked.Load()
	film := h.job(7, keep.Job{}) // other work goes on, and asks nobody
	if s = h.settle(); h.visited(film.ID) != 1 || l.asked.Load() != asked || s.wait != showsBlockedCheck {
		t.Fatalf("asked %d times more, sleeps %+v", l.asked.Load()-asked, s)
	}
	h.elapse(s)
	if s = h.settle(); h.keptOf(second) != 0 || s.wait != showsBlockedCheck {
		t.Fatalf("%d kept, sleeps %+v", h.keptOf(second), s)
	}
	l.old.Store(false) // it crashed
	h.elapse(s)
	if s = h.settle(); h.keptOf(second) != 1 || h.keptOf(first) != 0 || s.wait != 24*time.Hour {
		t.Fatalf("%d and %d kept, sleeps %+v", h.keptOf(first), h.keptOf(second), s)
	}

	l.old.Store(true)
	third := h.show(l, 3, longAgo)
	h.settle()
	l.old.Store(false)
	check(t, h.c.Publish(ctx, cluster.TopicMembers, []byte("b"))) // it says so
	s = h.settle()
	if h.keptOf(third) != 1 {
		t.Fatalf("%d kept after the older server left", h.keptOf(third))
	}

	// One that comes and goes while no show is due can have ended one too.
	must(h.db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, second.ID))
	check(t, h.c.Publish(ctx, cluster.TopicMembers, []byte("c")))
	if s = h.settle(); h.keptOf(second) != 0 {
		t.Fatalf("%d kept of the show it ended", h.keptOf(second))
	}

	// One that comes while shows are looked at ends that before the next show.
	l.onRead = func(core.RatingKey) {
		l.old.Store(true)
		check(t, h.c.Publish(ctx, cluster.TopicMembers, []byte("d")))
	}
	read := len(l.reads())
	h.elapse(s)
	if s = h.settle(); len(l.reads()) != read+1 || s.wait != showsBlockedCheck {
		t.Fatalf("%d shows read, sleeps %+v", len(l.reads())-read, s)
	}
}

// A job of an episode the show does not want any more ends without a step,
// although no show is looked at because of an older server.
func TestStoppedShowRunsNoJob(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	l := h.library()
	show := h.show(l, 1, longAgo)
	h.start()
	h.settle()
	l.old.Store(true)
	must(h.s.RemoveReason(ctx, show.ID, reason))
	h.settle()
	k := must(h.view.Find(ctx, core.EpisodeKey(1, 1, 1), keep.ScopeTitle, keep.AutoSlot))
	j := must(h.s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	h.settle()
	if got := must(h.view.Job(ctx, j.ID)); got.Status != keep.JobCancelled || h.visited(j.ID) != 0 {
		t.Fatalf("%d steps, %+v", h.visited(j.ID), got)
	}
}

// A new term clears up what was left of a show that is gone, although no show
// is due.
func TestLostShowAtTermStart(t *testing.T) {
	h := newHarness(t)
	l := h.library()
	show := h.show(l, 1, longAgo, longAgo)
	h.start()
	h.settle()
	must(h.db.ExecContext(t.Context(), `DELETE FROM keep_titles WHERE id=?`, show.ID))
	h.c.cycle(t)
	h.idle()
	if left := must(h.view.List(t.Context())); len(left) != 0 || h.keptOf(show) != 0 {
		t.Fatalf("left %+v", left)
	}
}
