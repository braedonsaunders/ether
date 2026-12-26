package runner

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// ruled is a household whose titles stop after one try, each search by the rules of its profile.
type ruled struct {
	*harness
	svc    keep.Service
	person keep.Principal
	edits  int
	mu     sync.Mutex
	rules  map[string]string
	tries  int
	older  bool // a server of an older version is up
	seen   []search1
	all    int
	after  func(n int) // called after so many searches, without mu
}

type search1 struct {
	title, job int64
	tried      int
	list       bool
	rules      string
}

func newRuled(t *testing.T, films int) *ruled {
	t.Helper()
	h := &ruled{harness: newHarness(t), rules: map[string]string{"HD": "1:a", "4K": "1:x"}, tries: 1, person: keep.Principal{ID: 1, Owner: true}}
	h.svc = keep.Service{Store: h.s, Enabled: func() bool { return true }, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}
	h.walks = func(leader *keep.Store) *keep.Walks {
		s := h.svc
		s.Store = leader
		return &keep.Walks{Service: s}
	}
	h.rec = &Reconcile{Observe: func(context.Context, string, func(context.Context) (time.Time, error)) debrid.Observation {
		panic("unexpected account read")
	}}
	h.s.SetTries(func() int { h.mu.Lock(); defer h.mu.Unlock(); return h.tries }, nil)
	h.s.SetRules(func() map[string]string { h.mu.Lock(); defer h.mu.Unlock(); return maps.Clone(h.rules) },
		func(context.Context) (bool, error) { h.mu.Lock(); defer h.mu.Unlock(); return !h.older, nil })
	h.step = func(ctx context.Context, j keep.Job) Result {
		profile := must(h.s.Get(ctx, j.KeepID)).Profile
		rules := h.s.Rules(profile)
		if err := h.s.Judged(ctx, j, rules); err != nil {
			return Result{Err: err}
		}
		core.NoteSourceAnswer(ctx, core.SourceAnswered, time.Time{})
		h.mu.Lock()
		h.seen = append(h.seen, search1{j.TitleKey.TMDB(), j.ID, j.TriesUsed(), j.OfList(), rules})
		h.all++
		n, all, after := len(h.seen), h.all, h.after
		h.mu.Unlock()
		if after != nil {
			after(n)
		}
		return Result{Verdict: Exhausted, Attempts: []keep.Attempt{{ReleaseID: fmt.Sprint("r", all), Outcome: keep.NZBIncomplete}}}
	}
	for n := range int64(films) {
		must(h.svc.Keep(t.Context(), h.person, core.MovieKey(n+1)))
	}
	return h
}

func (h *ruled) set(change func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change()
}

// edit saves the settings with other rules for HD, and maybe another number of tries.
func (h *ruled) edit(rules string, tries int) {
	h.set(func() { h.rules["HD"], h.tries = rules, tries })
	h.edits++
	Runner{Store: h.s, Reconcile: h.rec}.SearchesChanged(h.t.Context(), fmt.Sprint(h.edits))
}

// took are the searches since it was called last.
func (h *ruled) took() (out []search1) {
	h.set(func() { out, h.seen = h.seen, nil })
	return out
}

func (h *ruled) none(when string) {
	h.t.Helper()
	if got := h.took(); len(got) != 0 {
		h.t.Fatalf("%s: searched for %+v", when, got)
	}
}

// waits settles, and wants the leader to wait for the end of the edits, or for nothing.
func (h *ruled) waits(when string, want time.Duration) sleep {
	h.t.Helper()
	s := h.settle()
	if s.armed != (want > 0) || s.wait != want {
		h.t.Fatalf("%s: it waits for %v (%t), want %v", when, s.wait, s.armed, want)
	}
	return s
}

// over waits for the end of the edits, and then for nothing.
func (h *ruled) over(when string) sleep {
	h.t.Helper()
	h.elapse(h.waits(when, time.Minute))
	return h.waits(when+", a minute later", 0)
}

// begins has the titles stop, by the rules 1:a.
func (h *ruled) begins(films int) {
	h.t.Helper()
	h.edits++
	Runner{Store: h.s, Reconcile: h.rec}.SearchesChanged(h.t.Context(), fmt.Sprint(h.edits))
	h.start()
	h.waits("at the start", 0)
	if got := h.took(); len(got) != films {
		h.t.Fatalf("at the start: %+v", got)
	}
}

// once wants each of these films to have been searched for once, anew and for a list.
func (h *ruled) once(when, rules string, films ...int64) {
	h.t.Helper()
	got := h.took()
	var titles []int64
	for _, s := range got {
		if titles = append(titles, s.title); s.tried != 0 || !s.list || s.rules != rules {
			h.t.Errorf("%s: %+v", when, s)
		}
	}
	if slices.Sort(titles); !slices.Equal(titles, films) {
		h.t.Fatalf("%s: searched for %v, want %v", when, titles, films)
	}
}

// The rules of a profile change in every way that somebody can save them. The titles that have
// stopped are searched for once, a minute after the last edit, and only if their rules are others
// then than when they stopped.
func TestChangedRulesSearchOnce(t *testing.T) {
	const step = 20 * time.Second
	h := newRuled(t, 3)
	h.begins(3)

	h.edit("1:b", 1)
	h.waits("after an edit", time.Minute)
	h.clock.add(step)
	h.edit("1:c", 1)
	s := h.waits("after two edits", time.Minute)
	h.none("after two edits")
	h.elapse(s)
	h.waits("a minute later", 0)
	h.once("two edits", "1:c", 1, 2, 3)

	h.edit("1:c", 1)
	h.over("the same again")
	h.none("the same again")

	h.edit("1:d", 1)
	h.waits("an edit", time.Minute)
	h.clock.add(step)
	h.edit("1:c", 1)
	h.over("taken back")
	h.none("taken back")

	// More tries alone: they go on with what they have tried. With other rules too: one search
	// with all their tries, and not both.
	h.edit("1:c", 2)
	h.over("more tries")
	if got := h.took(); len(got) != 3 || got[0].tried != 1 {
		t.Fatalf("more tries: %+v", got)
	}
	h.edit("1:d", 3)
	s = h.waits("more tries and other rules", time.Minute)
	h.none("more tries and other rules")
	h.set(func() { h.tries = 1 })
	h.elapse(s)
	h.waits("then", 0)
	h.once("more tries and other rules", "1:d", 1, 2, 3)

	// Taken back within the minute, they go on as with more tries alone.
	h.edit("1:e", 2)
	h.waits("both", time.Minute)
	h.none("both")
	h.edit("1:d", 2)
	h.over("the rules taken back")
	if got := h.took(); len(got) != 3 || got[0].tried != 1 {
		t.Errorf("the rules taken back: %+v", got)
	}
	// Rules that were named in another way, by another version of Ether, are no others.
	h.edit("2:z", 2)
	h.over("another mark")
	h.edit("2:y", 2)
	h.elapse(h.waits("then an edit", time.Minute))
	h.waits("a minute later", 24*time.Hour) // each has a second try left
	h.once("after another mark", "2:y", 1, 2, 3)
}

// Another server leads from some moment on, or this one starts again. It compares anew, the minute
// begins anew with it, and no search is lost or made twice.
func TestChangedRulesOverARestart(t *testing.T) {
	h := newRuled(t, 2)
	h.begins(2)
	again := func() { h.stop(); h.start() }

	h.edit("1:b", 1)
	h.waits("an edit", time.Minute)
	h.clock.add(20 * time.Second)
	again()
	h.waits("the next leader", time.Minute)
	h.clock.add(20 * time.Second)
	h.edit("1:a", 1)
	h.over("taken back")
	h.none("taken back")

	h.stop()
	h.set(func() { h.rules["HD"] = "1:c" }) // nobody led when it was saved
	h.start()
	s := h.waits("the next leader", time.Minute)
	h.none("the next leader")
	h.elapse(s)
	h.waits("a minute later", 0)
	h.once("a minute later", "1:c", 1, 2)
	again()
	h.waits("the next leader", 0)
	h.none("the next leader")
}

// While a server of an older version is up nobody is searched for anew. Once it has left, the
// change still counts.
func TestChangedRulesBesideAnOlderServer(t *testing.T) {
	h := newRuled(t, 1)
	h.begins(1)
	h.set(func() { h.older = true })
	h.edit("1:b", 1)
	h.elapse(h.waits("beside it", time.Minute))
	h.elapse(h.waits("a minute later", keep.KnownRetry))
	h.waits("it is still there", keep.KnownRetry)
	h.none("beside it")
	h.set(func() { h.older = false })
	check(t, h.c.Publish(t.Context(), cluster.TopicMembers, nil))
	h.waits("without it", 0) // the edit is over for long
	h.once("without it", "1:b", 1)

	// It gives a title another profile, and tells nobody.
	check(t, h.other.MoveProfiles(t.Context(), []keep.ProfileMove{{From: "HD", To: "4K"}}))
	h.none("nobody was told")
	check(t, h.c.Publish(t.Context(), cluster.TopicMembers, nil))
	h.waits("it left", 0)
	h.once("it left", "1:x", 1)
}

// While something is to be compared or somebody waits, a turn always says when it goes on.
func TestRulesHaveANextTurn(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	const left = 20 * time.Second
	for _, tc := range []struct {
		look, some bool
		quiet      time.Time
		older      bool
		again      bool
		in         time.Duration
	}{
		{quiet: now.Add(left)},
		{quiet: now},
		{older: true},
		{look: true, quiet: now.Add(left), in: left},
		{look: true, quiet: now.Add(left), older: true, in: left},
		{look: true, quiet: now, again: true}, // it ended in the middle of the turn, too late to compare
		{look: true, quiet: now.Add(-left), again: true},
		{look: true, again: true},
		{look: true, quiet: now, older: true, in: keep.KnownRetry},
		{some: true, quiet: now.Add(left), in: left},
		{some: true, quiet: now, again: true},
		{some: true, quiet: now, older: true, in: keep.KnownRetry},
		{look: true, some: true, quiet: now.Add(left), in: left},
		{look: true, some: true, quiet: now, again: true},
		{look: true, some: true, quiet: now, older: true, in: keep.KnownRetry},
	} {
		st := rulesState{look: tc.look, some: tc.some, quiet: tc.quiet}
		again, in := st.next(now, tc.older)
		if again != tc.again || in != tc.in {
			t.Errorf("%+v: again %t, in %v", tc, again, in)
		}
	}
}

// The minute after an edit ends while a turn runs that something else has begun.
func TestChangedRulesWhenTheMinuteEndsInATurn(t *testing.T) {
	h := newRuled(t, 1)
	h.begins(1)
	h.edit("1:b", 1)
	h.waits("an edit", time.Minute)
	h.clock.add(59 * time.Second)
	h.set(func() {
		h.after = func(n int) {
			if n == 1 {
				h.clock.add(2 * time.Second)
			}
		}
	})
	must(h.svc.Keep(t.Context(), h.person, core.MovieKey(2)))
	h.waits("two seconds later", 0)
	got := h.took()
	if len(got) != 2 || got[0].title != 2 || got[0].list || got[1].title != 1 || !got[1].list || got[1].rules != "1:b" {
		t.Errorf("%+v", got)
	}
}

// While the titles of one profile are searched for somebody edits another one, and takes that back.
// None of the other's titles is searched for.
func TestChangedRulesEditedAmongTheSearches(t *testing.T) {
	h := newRuled(t, 3)
	h.begins(3)
	must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='4K' WHERE title_key=?`, int64(core.MovieKey(3))))
	must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET rules='1:x' WHERE title_key=?`, int64(core.MovieKey(3))))
	h.set(func() {
		h.after = func(n int) {
			if n == 1 {
				h.set(func() { h.rules["4K"] = "1:y" })
				Runner{Store: h.s, Reconcile: h.rec}.SearchesChanged(t.Context(), "4K")
			}
		}
	})
	h.edit("1:b", 1)
	h.elapse(h.waits("an edit", time.Minute))
	h.waits("the other edit", time.Minute)
	h.set(func() { h.rules["4K"] = "1:x" })
	Runner{Store: h.s, Reconcile: h.rec}.SearchesChanged(t.Context(), "back")
	h.over("taken back")
	h.once("in the end", "1:b", 1, 2)
}

// The rules change while the last try of a title is on its way, and the minute after that is over
// before it comes to nothing. The title is searched for then, without another edit, and once.
func TestChangedRulesBeforeALateEnd(t *testing.T) {
	h := newRuled(t, 1)
	step, late := h.step, false
	h.step = func(ctx context.Context, j keep.Job) Result {
		if !late {
			late = true // it looks again for as long as its add is open
			check(t, h.s.Judged(ctx, j, h.s.Rules("HD")))
			return Result{Verdict: Retry, Err: &core.SourceCooldownError{Until: h.clock.now().Add(5 * time.Minute), Cause: core.ErrSourceUnavailable}}
		}
		if h.all == 0 {
			h.all++
			return Result{Verdict: Exhausted, Attempts: []keep.Attempt{{ReleaseID: "r", Outcome: keep.NZBIncomplete}}}
		}
		return step(ctx, j)
	}
	Runner{Store: h.s, Reconcile: h.rec}.SearchesChanged(t.Context(), "before")
	h.start()
	h.settle()
	h.edit("1:b", 1)
	h.elapse(h.waits("an edit", time.Minute))
	open := h.settle()
	h.none("while its add is open")
	h.elapse(open)
	h.waits("when it has stopped", 0)
	h.once("when it has stopped", "1:b", 1)
}

// A title that gets another profile is one whose rules are others, whichever server gave it. One
// whose profile was renamed is not, nor one whose new profile has the same rules.
func TestAnotherProfileIsOtherRules(t *testing.T) {
	h := newRuled(t, 2)
	h.begins(2)
	ctx := t.Context()
	h.set(func() { h.rules["Films"] = "1:a" })
	check(t, h.s.MoveProfiles(ctx, []keep.ProfileMove{{From: "HD", To: "Films", Renamed: true}}))
	h.s.Changed(ctx)
	h.waits("renamed", 0)
	h.none("renamed")
	check(t, h.s.MoveProfiles(ctx, []keep.ProfileMove{{From: "Films", To: "HD"}}))
	h.over("the same rules")
	h.none("the same rules")

	check(t, h.s.MoveProfiles(ctx, []keep.ProfileMove{{From: "HD", To: "4K"}}))
	h.elapse(h.waits("another profile", time.Minute))
	h.waits("a minute later", 0)
	h.once("another profile", "1:x", 1, 2)

	check(t, h.other.MoveProfiles(ctx, []keep.ProfileMove{{From: "4K", To: "HD"}}))
	check(t, h.c.Publish(ctx, Topic, []byte(otherProfile))) // as the other server's transaction does
	h.elapse(h.waits("by another server", time.Minute))
	h.waits("a minute later", 0)
	h.once("by another server", "1:a", 1, 2)
}

// Hundreds of titles have stopped when their profile is changed, and in the middle of their
// searches a person has some titles searched for. That list goes on at once: only what waits
// already is before it, and nothing new is begun until it is through. In the end each title was
// searched for once, also those that were in both.
func TestChangedRulesLeaveAPersonsListFirst(t *testing.T) {
	const films, own, both, waiting = 500, 30, 5, 10
	h := newRuled(t, films)
	h.begins(films)
	var titles []keep.WalkTitle
	for n := range int64(own) {
		k := must(h.svc.Keep(t.Context(), h.person, core.MovieKey(1000+n)))
		titles = append(titles, keep.WalkTitle{Key: k.TitleKey})
	}
	h.waits("the others", 0)
	if got := h.took(); len(got) != own {
		t.Fatalf("the others: %d", len(got))
	}
	for n := range int64(both) {
		titles = append(titles, keep.WalkTitle{Key: core.MovieKey(films - n)})
	}
	pressed := 0
	h.set(func() {
		h.after = func(n int) {
			if n == 123 {
				pressed = n
				search(t, h.svc, h.person, titles)
			}
		}
	})
	h.edit("1:b", 1)
	h.elapse(h.waits("an edit", time.Minute))
	h.waits("in the end", 0)
	got := h.took()
	searched, before, left := map[int64]int{}, 0, own+both
	for i, s := range got {
		searched[s.title]++
		if s.title >= 1000 || s.title > films-both {
			left--
		} else if i >= pressed && left > 0 {
			before++
		}
	}
	if pressed == 0 || before > waiting {
		t.Errorf("%d of the changed titles were searched for before the last of the person's list", before)
	}
	if len(searched) != films+own || len(got) != films+own {
		t.Errorf("%d searches for %d titles, want %d", len(got), len(searched), films+own)
	}
}

// Where no title has stopped an edit is one look, a minute later, and nothing else.
func TestChangedRulesOfNothing(t *testing.T) {
	h := newRuled(t, 0)
	h.begins(0)
	h.edit("1:b", 1)
	h.quiet(h.over("an edit"))
}
