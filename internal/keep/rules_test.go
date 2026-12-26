package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What follows for a title that has stopped, by what is written down of its rules, the rules of
// today and its tries.
func TestWhatFollowsForAStoppedTitle(t *testing.T) {
	for _, tc := range []struct {
		name string
		j    stoppedJob
		want stoppedNext
	}{
		{"nothing has changed", stoppedJob{adds: 10, rules: "1:a", today: "1:a"}, stoppedStays},
		{"no rules yet", stoppedJob{adds: 10, today: "1:a"}, stoppedNote},
		{"other rules", stoppedJob{adds: 10, rules: "1:a", today: "1:b"}, stoppedAnew},
		{"tries left", stoppedJob{adds: 9, rules: "1:a", today: "1:a"}, stoppedGoesOn},
		{"tries left, no rules yet", stoppedJob{adds: 9, today: "1:a"}, stoppedGoesOn},
		{"tries left and other rules", stoppedJob{adds: 9, rules: "1:a", today: "1:b"}, stoppedAnew},
		{"named in another way", stoppedJob{adds: 10, rules: "1:a", today: "2:a"}, stoppedNote},
		{"no such profile", stoppedJob{adds: 10, rules: "1:a"}, stoppedStays},
		{"no such profile, tries left", stoppedJob{adds: 9, rules: "1:a"}, stoppedGoesOn},
		{"its own release alone", stoppedJob{adds: 10, exact: true, rules: "1:a", today: "1:b"}, stoppedNote},
	} {
		if got := tc.j.next(10); got != tc.want {
			t.Errorf("%s: it %s, want %s", tc.name, got, tc.want)
		}
	}
}

// ruledWorld is a leader whose profiles have rules that a test changes.
type ruledWorld struct {
	*walkWorld
	rules map[string]string
	known bool
}

func newRuledWorld(t *testing.T) *ruledWorld {
	t.Helper()
	w := &ruledWorld{walkWorld: newWalkWorld(t), rules: map[string]string{"HD": "1:a", "4K": "1:x"}, known: true}
	w.svc.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }
	w.term()
	w.s.SetRules(func() map[string]string { return w.rules }, func(context.Context) (bool, error) { return w.known, nil })
	return w
}

// stop ends the last job of a keep after ten tries, by the rules of now.
func (w *ruledWorld) stop(keep int64) Job {
	w.t.Helper()
	ctx := w.t.Context()
	j := atWork(w.t, w.s, keep)
	w.exec(`UPDATE keep_jobs SET status='running',owner_node='n',lease_until=? WHERE id=?`, ms(w.clock.db.Add(time.Hour)), j.ID)
	check(w.t, w.s.Judged(ctx, j, w.s.Rules(must(w.s.Get(ctx, keep)).Profile)))
	j = must(w.s.Job(ctx, j.ID))
	j.Status, j.Outcome, j.Adds = JobFailed, JobExhausted, 10
	return must(w.s.UpdateJob(ctx, j))
}

// some is whether the rules of some stopped title are others.
func (w *ruledWorld) some() bool {
	w.t.Helper()
	some, err := w.s.OtherRules(w.t.Context(), w.today())
	check(w.t, err)
	return some
}

// today are the rules as a turn asks for them.
func (w *ruledWorld) today() RulesToday {
	w.t.Helper()
	today := must(w.s.RulesToday(w.t.Context()))
	if today.Known != w.known {
		w.t.Fatalf("known: %t, want %t", today.Known, w.known)
	}
	return today
}

// searches has the next ones searched for.
func (w *ruledWorld) searches() (begun int, more bool, at time.Time) {
	w.t.Helper()
	w.next() // the turn of a list comes before
	begun, more, at, err := w.walks.SearchChanged(w.t.Context(), w.today())
	check(w.t, err)
	return begun, more, at
}

// through has all of them searched for, each of which stops at once, and says how many there were.
func (w *ruledWorld) through() (all int) {
	w.t.Helper()
	for range 100 {
		begun, more, at := w.searches()
		if all += begun; !more {
			return all
		} else if !at.IsZero() {
			w.t.Fatalf("after %d it waits until %v", all, at)
		}
		w.ends()
	}
	w.t.Fatal("there is no end")
	return 0
}

// ends has the new jobs stop as well.
func (w *ruledWorld) ends() {
	w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL WHERE batch='` + rulesBatch + `' AND status='queued'`)
}

func (w *ruledWorld) rulesOf(j Job) (rules string) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT rules FROM keep_jobs WHERE id=?`, j.ID).Scan(&rules))
	return rules
}

// Every new job has the rules of its profile, whoever makes it, until it searches by others.
func TestAJobHasTheRulesOfItsProfile(t *testing.T) {
	w := newRuledWorld(t)
	ctx := t.Context()
	k := must(w.svc.Keep(ctx, w.one, core.MovieKey(1)))
	j := atWork(t, w.s, k.ID)
	if got := w.rulesOf(j); got != "1:a" {
		t.Errorf("kept: %q", got)
	}
	w.rules["HD"] = "1:b"
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=1,due_at=1`)
	must(w.svc.Act(ctx, w.one, k.TitleKey, ActionSearch))
	if j = atWork(t, w.s, k.ID); w.rulesOf(j) != "1:b" {
		t.Errorf("pressed: %q", w.rulesOf(j))
	}
	w.exec(`UPDATE keep_jobs SET status='running',owner_node='n',lease_until=? WHERE id=?`, ms(w.clock.db.Add(time.Hour)), j.ID)
	j = must(w.s.Job(ctx, j.ID))
	other := j
	other.OwnerNode = "m"
	for _, tc := range []struct {
		by    Job
		rules string
		want  string
	}{{other, "1:c", "1:b"}, {j, "", "1:b"}, {j, "1:c", "1:c"}} {
		check(t, w.s.Judged(ctx, tc.by, tc.rules))
		if got := w.rulesOf(j); got != tc.want {
			t.Errorf("%q written by %s: %q, want %q", tc.rules, tc.by.OwnerNode, got, tc.want)
		}
	}
	w.rules["HD"] = "" // nobody can say
	must(w.svc.Keep(ctx, w.one, core.MovieKey(2)))
	if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE rules=''`); n != 1 {
		t.Errorf("%d jobs without rules", n)
	}
}

// A new search has all tries, goes on the lists' part and behind people, counts as nobody's press,
// and is the only one for its change, whatever becomes of it.
func TestSearchForOtherRules(t *testing.T) {
	w := newRuledWorld(t)
	ctx := t.Context()
	k := must(w.svc.Keep(ctx, w.one, core.MovieKey(1)))
	old, presses := w.stop(k.ID), w.s.AddStatus().Presses
	if w.some() {
		t.Fatal("before an edit")
	}
	w.rules["HD"] = "1:b"
	if !w.some() {
		t.Fatal("an edit is not seen")
	}
	if begun, more, at := w.searches(); begun != 1 || !more || !at.IsZero() {
		t.Fatalf("%d begun, %t, %v", begun, more, at)
	}
	j := atWork(t, w.s, k.ID)
	if j.ID == old.ID || j.TriesUsed() != 0 || j.Status != JobQueued || !j.OfList() || !j.Unattended(false) || w.s.AddStatus().Presses != presses || w.rulesOf(j) != "1:b" {
		t.Errorf("%+v by %s, %d presses", j, w.rulesOf(j), w.s.AddStatus().Presses-presses)
	}
	if n := w.count(`SELECT rank FROM keep_jobs WHERE id=` + fmt.Sprint(j.ID)); n != 1 {
		t.Errorf("its rank is %d", n)
	}
	if got := must(w.s.Job(ctx, old.ID)); got.Status != JobFailed || got.Adds != 10 {
		t.Errorf("the old one: %+v", got)
	}
	if begun, more, _ := w.searches(); begun != 0 || more {
		t.Errorf("once more: %d, %t", begun, more)
	}
	w.ends() // without having asked anybody
	if w.some() {
		t.Error("it is searched for again")
	}
	w.rules["HD"] = "1:c"
	if !w.some() || w.through() != 1 {
		t.Error("the next edit counts for nothing")
	}
}

// Who gets no search, for it is the wrong thing to do or not for Ether to do by itself. The change
// is over for such a title: it stands before no other, and nobody asks for it again.
func TestNotSearchedForOtherRules(t *testing.T) {
	for _, tc := range []struct {
		name  string
		do    func(*ruledWorld, Keep, Job)
		begun int
		// answered: the change is written down as over for it.
		answered bool
	}{
		{"nothing", func(*ruledWorld, Keep, Job) {}, 1, true},
		{"a press", func(w *ruledWorld, k Keep, _ Job) {
			must(w.svc.Act(w.t.Context(), w.one, k.TitleKey, ActionSearch))
		}, 0, false},
		{"given up", func(w *ruledWorld, k Keep, _ Job) {
			must(w.svc.UnkeepTitle(w.t.Context(), w.one, k.TitleKey))
		}, 0, false},
		{"a pick", func(w *ruledWorld, _ Keep, j Job) {
			w.exec(`UPDATE keep_jobs SET reason='picked' WHERE id=?`, j.ID)
		}, 0, false},
		{"a copy", func(w *ruledWorld, k Keep, _ Job) {
			w.account("p", "c", "a")
			w.bind(k, w.torrent(9), true)
		}, 0, false},
		{"a strict pin", func(w *ruledWorld, k Keep, _ Job) { w.pin(k.TitleKey, false) }, 0, true},
		{"a pin that lets others in", func(w *ruledWorld, k Keep, _ Job) { w.pin(k.TitleKey, true) }, 1, true},
		{"no rules known", func(w *ruledWorld, _ Keep, j Job) { w.exec(`UPDATE keep_jobs SET rules='' WHERE id=?`, j.ID) }, 0, true},
		{"rules by another mark", func(w *ruledWorld, _ Keep, j Job) { w.exec(`UPDATE keep_jobs SET rules='0:z' WHERE id=?`, j.ID) }, 0, true},
		{"nobody can say what they are now", func(w *ruledWorld, _ Keep, _ Job) { w.rules["HD"] = "" }, 0, false},
		{"taken back", func(w *ruledWorld, _ Keep, _ Job) { w.rules["HD"] = "1:a" }, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRuledWorld(t)
			ctx := t.Context()
			k := must(w.svc.Keep(ctx, w.one, core.EpisodeKey(7, 1, 1)))
			last := must(w.svc.Keep(ctx, w.one, core.MovieKey(2)))
			j := w.stop(k.ID)
			w.stop(last.ID)
			w.rules["HD"] = "1:b"
			tc.do(w, k, j)
			others := 1
			if w.rules["HD"] != "1:b" {
				others = 0
			}
			w.some() // which writes down what nobody knows
			before := w.count(`SELECT COUNT(*) FROM keep_jobs`)
			if got := w.through(); got != tc.begun+others || w.count(`SELECT COUNT(*) FROM keep_jobs`) != before+got {
				t.Errorf("%d begun, want %d", got, tc.begun+others)
			}
			if w.some() {
				t.Error("it is asked about again")
			}
			if tc.answered && w.rulesOf(j) != "1:b" {
				t.Errorf("it has the rules %s", w.rulesOf(j))
			}
		})
	}
}

// An episode that only its show keeps is searched for if the show does so by itself.
func TestOtherRulesOfAShow(t *testing.T) {
	for _, auto := range []bool{true, false} {
		h := newHousehold(t)
		w := &ruledWorld{walkWorld: &walkWorld{readyWorld: &readyWorld{t: t, s: h.s, db: h.db}, svc: wishes(h.s)}, known: true}
		w.rules = map[string]string{}
		w.s.SetRules(func() map[string]string { return w.rules }, nil)
		w.term()
		show := h.keep(1, 1)
		k := must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot))
		w.rules[k.Profile] = "1:a"
		must(h.s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobAdd}))
		w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL WHERE keep_id=?`, k.ID)
		w.exec(`UPDATE keep_titles SET monitor=? WHERE id=?`, string(must(json.Marshal(ShowPolicy{Policy: Policy{All: true}, Auto: auto}))), show.ID)
		w.rules[k.Profile] = "1:b"
		begun, _, _, err := w.walks.SearchChanged(t.Context(), w.today())
		if check(t, err); (begun == 1) != auto || w.some() {
			t.Errorf("by itself %t: %d begun", auto, begun)
		}
	}
}

func (w *ruledWorld) pin(title core.RatingKey, others bool) {
	w.exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,fallback) VALUES(?,'r','{}',1,?)`, int64(title), store.BoolInt(others))
}

// More episodes than can wait, of a show that an import is not done with, stand before no other
// title. They have their turn when it is.
func TestOtherRulesDuringAnImport(t *testing.T) {
	h := newHousehold(t)
	w := &ruledWorld{walkWorld: &walkWorld{readyWorld: &readyWorld{t: t, s: h.s, db: h.db, clock: h.clock}, svc: wishes(h.s)}, rules: map[string]string{}, known: true}
	w.s.SetRules(func() map[string]string { return w.rules }, nil)
	w.term()
	const episodes = rulesWaiting + 1
	h.keep(1, episodes)
	film := must(wishes(h.s).Keep(t.Context(), keeper, core.MovieKey(1)))
	profile := must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot)).Profile
	w.rules[profile], w.rules[film.Profile] = "1:a", "1:a"
	for e := 1; e <= episodes; e++ {
		must(h.s.AddJob(t.Context(), Job{KeepID: must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, e), ScopeTitle, AutoSlot)).ID, Kind: JobAdd}))
	}
	w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL`)
	must(h.s.AddJob(t.Context(), Job{KeepID: film.ID, Kind: JobAdd})) // the last in the line
	w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL`)
	w.exec(`INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at) VALUES('one',1,?,1,?,'{}',0)`, int64(core.ShowKey(1)), ImportKept)
	w.rules[profile], w.rules[film.Profile] = "1:b", "1:b"
	if begun, _, _, err := w.walks.SearchChanged(t.Context(), w.today()); err != nil || begun != 1 || atWork(t, w.s, film.ID).ID == 0 {
		t.Fatalf("%d begun, %v", begun, err)
	}
	w.ends()
	if begun, more, at, err := w.walks.SearchChanged(t.Context(), w.today()); err != nil || begun != 0 || !more || at.IsZero() {
		t.Errorf("until it is done: %d begun, %t, %v, %v", begun, more, at, err)
	}
	w.exec(`DELETE FROM keep_imports`)
	if got := w.through(); got != episodes {
		t.Errorf("then %d begun", got)
	}
}

// Twelve titles in front that nobody may search for do not keep the thirteenth from its turn, and
// each is asked about once.
func TestRefusedTitlesStandBeforeNoOther(t *testing.T) {
	w := newRuledWorld(t)
	const pinned = rulesWaiting + 2
	for n := range int64(pinned) {
		k := must(w.svc.Keep(t.Context(), w.one, core.MovieKey(n+1)))
		w.stop(k.ID)
		w.pin(k.TitleKey, false)
	}
	last := must(w.svc.Keep(t.Context(), w.one, core.MovieKey(99)))
	w.stop(last.ID)
	w.rules["HD"] = "1:b"
	if begun, more, at := w.searches(); begun != 0 || !more || !at.IsZero() {
		t.Fatalf("%d begun, %t, %v", begun, more, at)
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE rules='1:b'`); n != rulesWaiting {
		t.Errorf("%d of them had their turn", n)
	}
	if begun, _, _ := w.searches(); begun != 1 || atWork(t, w.s, last.ID).ID == 0 {
		t.Errorf("then %d begun", begun)
	}
	if begun, more, _ := w.searches(); begun != 0 || more {
		t.Errorf("in the end %d, %t", begun, more)
	}
}

// While an older server is up nothing is begun or written down. What it was not told of is still
// there when it has left, whether it came before the comparison or in the middle.
func TestOtherRulesAndAnOlderServer(t *testing.T) {
	w := newRuledWorld(t)
	const films = rulesWaiting + 3
	for n := range int64(films) {
		w.stop(must(w.svc.Keep(t.Context(), w.one, core.MovieKey(n+1))).ID)
	}
	w.rules["HD"], w.known = "1:b", false
	if w.some() {
		t.Error("compared beside it")
	}
	w.known = true
	if !w.some() {
		t.Fatal("not seen when it has left")
	}
	if begun, _, _ := w.searches(); begun != rulesWaiting {
		t.Fatalf("%d begun", begun)
	}
	w.ends()
	w.known = false
	if begun, more, at := w.searches(); begun != 0 || !more || !at.After(w.clock.db) {
		t.Errorf("beside it: %d begun, %t, %v", begun, more, at)
	}
	w.known = true
	if got := w.through(); got != films-rulesWaiting {
		t.Errorf("then %d", got)
	}
}

// More titles than one portion have rules that nobody knows, and an older server comes while they
// are written down. It is asked once who is up, so this ends.
func TestUnknownRulesAreWrittenDownInTheEnd(t *testing.T) {
	w := newRuledWorld(t)
	const films = 300
	for n := range int64(films) {
		w.stop(must(w.svc.Keep(t.Context(), w.one, core.MovieKey(n+1))).ID)
	}
	w.exec(`UPDATE keep_jobs SET rules=''`)
	asked := 0
	w.s.SetRules(func() map[string]string { return w.rules }, func(context.Context) (bool, error) { asked++; return asked == 1, nil })
	today := w.today()
	if some, err := w.s.OtherRules(t.Context(), today); err != nil || some || asked != 1 {
		t.Errorf("%t, %v, asked %d times", some, err, asked)
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE rules='1:a'`); n != films {
		t.Errorf("%d of %d are written down", n, films)
	}
}

// The rules change while the last try of a title is on its way, after the comparison. When that comes
// to nothing the leader is told to compare again, and only then.
func TestATitleStopsLate(t *testing.T) {
	for _, late := range []bool{false, true} {
		w := newRuledWorld(t)
		k := must(w.svc.Keep(t.Context(), w.one, core.MovieKey(1)))
		if late {
			w.rules["HD"] = "1:b"
		}
		if w.some() {
			t.Fatal("it has not stopped")
		}
		j := atWork(t, w.s, k.ID)
		j.Status, j.Outcome, j.Adds = JobFailed, JobExhausted, 10
		must(w.s.UpdateJob(t.Context(), j))
		if got := w.s.StoppedLate(); got != late || w.s.StoppedLate() {
			t.Errorf("late %t: told %t", late, got)
		}
		if w.some() != late {
			t.Errorf("late %t: not compared so", late)
		}
	}
}

// More tries and an edit that is taken back: those that the edit left out go on after it.
func TestMoreTriesAfterAnEditTakenBack(t *testing.T) {
	w := newRuledWorld(t)
	tries := 10
	w.s.SetTries(func() int { return tries }, nil)
	k := must(w.svc.Keep(t.Context(), w.one, core.MovieKey(1)))
	j := w.stop(k.ID)
	follow := func(last, want int) {
		t.Helper()
		if _, went, err := w.s.FollowTries(t.Context(), last, w.s.RulesToday); err != nil || went != want {
			t.Errorf("%d go on, %v; want %d", went, err, want)
		}
	}
	follow(0, 0)
	w.rules["HD"], tries = "1:b", 12
	follow(10, 0)
	w.rules["HD"] = "1:a"
	follow(0, 1) // as a leader does that finds none with other rules
	if got := must(w.s.Job(t.Context(), j.ID)); got.Status != JobQueued || got.Adds != 10 {
		t.Errorf("%+v", got)
	}
}

// Whoever presses Search or picks a release while such a job waits has a job of their own in its
// place, with all its tries, as with that of a list of titles. Once it runs, its search is on its way,
// and they have to wait. A list has to wait for either.
func TestAPressTakesOverFromOtherRules(t *testing.T) {
	for _, batch := range []string{rulesBatch, listBatch + "x"} {
		for _, status := range []JobStatus{JobQueued, JobRunning, JobParked} {
			w := newRuledWorld(t)
			ctx := t.Context()
			k := must(w.svc.Keep(ctx, w.one, core.MovieKey(1)))
			w.stop(k.ID)
			w.rules["HD"] = "1:b"
			if begun, _, _ := w.searches(); begun != 1 {
				t.Fatal(begun)
			}
			j := atWork(t, w.s, k.ID)
			w.exec(`UPDATE keep_jobs SET batch=?,adds=3 WHERE id=?`, batch, j.ID)
			switch status {
			case JobRunning:
				w.exec(`UPDATE keep_jobs SET status='running',owner_node='n',lease_until=? WHERE id=?`, ms(w.clock.db.Add(time.Hour)), j.ID)
			case JobParked:
				w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=?,due_at=? WHERE id=?`, ms(w.clock.db.Add(time.Hour)), ms(w.clock.db.Add(time.Hour)), j.ID)
			}
			if status != JobParked { // there a list may, as for any title that waits
				if _, err := w.svc.searches(ctx, k.TitleKey, true); !errors.Is(err, ErrBusy) {
					t.Errorf("%s, %s: by a list %v", batch, status, err)
				}
			}
			_, err := w.svc.Act(ctx, w.one, k.TitleKey, ActionSearch)
			next := atWork(t, w.s, k.ID)
			if status == JobRunning {
				if !errors.Is(err, ErrBusy) || next.ID != j.ID || next.Status != JobRunning {
					t.Errorf("%s, %s: %v, %+v", batch, status, err, next)
				}
			} else if err != nil || next.ID == j.ID || next.OfList() || next.Adds != 0 || next.Unattended(false) || must(w.s.Job(ctx, j.ID)).Status != JobCancelled {
				t.Errorf("%s, %s: %v, %+v", batch, status, err, next)
			}
		}
	}
}

func TestAPickTakesOverFromOtherRules(t *testing.T) {
	for _, status := range []JobStatus{JobQueued, JobRunning, JobParked} {
		f := newPickFixture(t)
		must(f.db.ExecContext(t.Context(), `UPDATE keep_jobs SET batch=? WHERE id=?`, rulesBatch, f.job(t).ID))
		was := f.setJob(t, status, map[JobStatus]JobOutcome{JobParked: JobNoRelease}[status])
		if !was.OfList() || was.Status != status {
			t.Fatalf("%s: %+v", status, was)
		}
		_, err := f.svc.Pick(t.Context(), f.manager, f.film.TitleKey, f.token(t, 0))
		now := f.job(t)
		if status == JobRunning {
			if !errors.Is(err, ErrBusy) || now.ID != was.ID || now.Status != JobRunning {
				t.Errorf("%s: %v, %+v", status, err, now)
			}
		} else if err != nil || now.ID == was.ID || now.Reason != ReasonPicked || now.OfList() || must(f.s.Job(t.Context(), was.ID)).Status != JobCancelled {
			t.Errorf("%s: %v, %+v", status, err, now)
		}
	}
}

// Of two versions that stopped each goes by its own profile, and one with other rules than before is
// searched for alone.
func TestOtherRulesOfOneVersion(t *testing.T) {
	w := newRuledWorld(t)
	ctx := t.Context()
	first := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, owner))
	must(w.s.AddJob(ctx, Job{KeepID: first.ID, Kind: JobAdd}))
	var second int64
	check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
		_, err := w.s.WithTx(tx).setVersions(ctx, []int64{first.ID}, []Version{{AutoSlot, "HD"}, {"v1", "4K"}})
		return err
	}))
	check(t, w.db.QueryRowContext(ctx, `SELECT id FROM keep_titles WHERE version_of=?`, first.ID).Scan(&second))
	if w.count(`SELECT COUNT(*) FROM keep_jobs WHERE keep_id=`+fmt.Sprint(second)) == 0 {
		must(w.s.AddJob(ctx, Job{KeepID: second, Kind: JobAdd}))
	}
	w.stop(first.ID)
	stopped := w.stop(second)
	w.rules["4K"] = "1:y"
	if begun, _, _ := w.searches(); begun != 1 || atWork(t, w.s, second).ID == stopped.ID {
		t.Errorf("%d begun", begun)
	}
}

// A title that lost its copy and stopped in the search for another is searched for as the others
// are.
func TestOtherRulesForALostCopy(t *testing.T) {
	lost, hashes := lossWorld(t, 2)
	w := &ruledWorld{walkWorld: &walkWorld{readyWorld: lost, svc: Service{Store: lost.s}, one: actor(1, "sources.manage")}, rules: map[string]string{}, known: true}
	profile := must(w.s.Get(t.Context(), 1)).Profile
	w.rules[profile] = "1:a"
	w.s.SetRules(func() map[string]string { return w.rules }, nil)
	w.term()
	for range 2 {
		w.outageReading("1! 1+", hashes)
	}
	w.repairs(RepairEnv{})
	old := w.stop(1)
	if old.Kind != JobPutBack {
		t.Fatalf("%+v", old)
	}
	w.rules[profile] = "1:b"
	if begun, _, _ := w.searches(); begun != 1 {
		t.Fatalf("%d begun", begun)
	}
	if j := atWork(t, w.s, 1); j.ID == old.ID || j.TriesUsed() != 0 || !j.OfList() {
		t.Errorf("%+v", j)
	}
}

// So many are begun at once, and not one more while these wait or while a person's list has a title
// to begin. If each of its titles waits for a source, they go on.
func TestOtherRulesWaitTheirTurn(t *testing.T) {
	w := newRuledWorld(t)
	ctx := t.Context()
	const films = rulesWaiting + 7
	for n := range int64(films) {
		w.stop(must(w.svc.Keep(ctx, w.one, core.MovieKey(n+1))).ID)
	}
	w.rules["HD"] = "1:b"
	if begun, more, at := w.searches(); begun != rulesWaiting || !more || !at.IsZero() {
		t.Fatalf("%d begun, %t, %v", begun, more, at)
	}
	if begun, more, at := w.searches(); begun != 0 || !more || !at.After(w.clock.db) {
		t.Errorf("while these wait: %d begun, %t, %v", begun, more, at)
	}
	titles := w.films(100, 2)
	w.search(titles)
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL WHERE batch='` + rulesBatch + `'`)
	if begun, more, _ := w.searches(); begun != 0 || !more {
		t.Errorf("beside a person's list: %d begun, %t", begun, more)
	}
	for range titles {
		if w.vain() == 0 {
			t.Fatal("the list has no turn")
		}
		w.next()
	}
	if begun, _, _ := w.searches(); begun != 7 {
		t.Errorf("while the list waits for its sources: %d begun", begun)
	}
}

// With 150,000 kept titles, of which some thousand have stopped, the next ones are found by the
// index of those that stopped, and no table that grows with the library is read whole: neither for
// the comparison, nor for one title, nor for more tries. The adds that are on their way are few, and
// may be. The statistics are those of a full library.
func TestStoppedTitlesByTheirIndex(t *testing.T) {
	w := newRuledWorld(t)
	const films, every = 150_000, 50
	pg := store.DialectOf(w.db) == store.Postgres
	series := `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<` + fmt.Sprint(films) + `) `
	w.exec(series + `INSERT INTO keep_titles(id,title_key,scope,slot,profile,created_at,updated_at) SELECT i,i*` + fmt.Sprint(int64(core.MovieKey(2)-core.MovieKey(1))) + `+` + fmt.Sprint(int64(core.MovieKey(1)-(core.MovieKey(2)-core.MovieKey(1)))) + `,'title','auto','HD',0,0 FROM n`)
	w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT id,'owner','1',0 FROM keep_titles`)
	w.exec(`INSERT INTO keep_bindings(keep_id,title_key) SELECT id,title_key FROM keep_titles`)
	for range 2 { // each has an older job, which counts for nothing
		w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,adds,rules,created_at,updated_at) SELECT id,title_key,1,1,'add',CASE WHEN id%` + fmt.Sprint(every) + `=0 THEN 'failed' ELSE 'done' END,CASE WHEN id%` + fmt.Sprint(every) + `=0 THEN 'exhausted' ELSE '' END,5,'1:a',0,0 FROM keep_titles ORDER BY id`)
	}
	// Others have an add on its way, or had lost a copy once.
	w.exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 SELECT 'd'||id,'p','torbox','a','c','k'||id,'keep',id,id,title_key,'c'||id,'i','n','pending',0,0,0 FROM keep_titles WHERE id%500=1`)
	w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,ended,why) SELECT id,id,'a','gone',1,1,1,'replaced' FROM keep_titles WHERE id%25=2`)
	w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,why) SELECT id,id,'a','gone',1,1,'' FROM keep_titles WHERE id%25=3`)
	w.exec(`ANALYZE`)
	if w.some() {
		t.Error("before an edit")
	}
	w.rules["HD"] = "1:b"
	today := w.today()
	and, args, mark := today.others, today.args, today.mark
	whole := regexp.MustCompile(`(?m)^SCAN [a-z_]+$|SCAN (keep_(titles|bindings|jobs|reasons|losses)|[bkjnlr])\b.*|Seq Scan on keep_(titles|bindings|jobs|reasons|losses)`)
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"the next ones": {`SELECT j.id` + stoppedSQL + and + ` ORDER BY j.id LIMIT 10`, args},
		"not known":     {`SELECT j.id` + stoppedSQL + and + ` AND substr(j.rules,1,2)<>? ORDER BY j.id LIMIT 256`, append(slices.Clone(args), mark)},
		"one title":     {`SELECT j.id` + stoppedSQL + ` AND j.id=? ORDER BY j.id LIMIT 1`, []any{int64(films)}},
		"more tries":    {`SELECT j.id` + stoppedSQL + ` AND j.adds<? ORDER BY j.id`, []any{10}},
	} {
		plan := explain(t, w.db, q.sql, q.args)
		rest := strings.NewReplacer("SCAN j USING INDEX keep_jobs_stopped", "", "SCAN j USING COVERING INDEX keep_jobs_stopped", "").Replace(plan)
		if name != "one title" && !strings.Contains(plan, "keep_jobs_stopped") || whole.MatchString(rest) || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s (PostgreSQL %t):\n%s", name, pg, plan)
		}
		t.Logf("%s (PostgreSQL %t):\n%s", name, pg, plan)
	}
	if begun, more, at := w.searches(); begun != rulesWaiting || !more || !at.IsZero() {
		t.Errorf("%d begun, %t, %v", begun, more, at)
	}
}

// What a failure to say it does to the change of the profile: it is not made.
func TestAnotherProfileIsSaidWithIt(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, owner))
	heard, fail := 0, errors.New("not sent")
	var err error
	defer s.OnProfile(func() { heard++ }, func(context.Context, *sql.Tx) error { return err })()
	move := func(renamed bool) error {
		return s.MoveProfiles(ctx, []ProfileMove{{From: must(s.Get(ctx, k.ID)).Profile, To: "4K", Renamed: renamed}})
	}
	if err = fail; !errors.Is(move(false), fail) || heard != 0 || must(s.Get(ctx, k.ID)).Profile != "HD" {
		t.Errorf("heard %d times, %+v", heard, must(s.Get(ctx, k.ID)))
	}
	if err = nil; move(false) != nil || heard != 1 {
		t.Errorf("heard %d times", heard)
	}
	must(s.db.ExecContext(ctx, `UPDATE keep_titles SET profile='HD'`))
	if move(true) != nil || heard != 1 {
		t.Errorf("a rename: heard %d times", heard)
	}
}
