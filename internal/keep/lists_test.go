package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

var listStates = []ListState{"", ListNew, ListBeyond, ListWaiting, ListAsking, ListKept, ListLeaving, ListLeft, ListStopped}

// Every state of a title with every fact.
func TestNextListed(t *testing.T) {
	whole := listFacts{whole: true, admits: true}
	on := whole
	on.on, on.counts = true, true
	beyond := whole
	beyond.on = true
	grown, first := on, on
	grown.asks = true
	first.imports = true
	part := listFacts{on: true, counts: true}
	partOfFirst := listFacts{on: true, counts: true, admits: true, imports: true}
	for _, c := range []struct {
		name string
		f    listFacts
		want map[ListState]ListState // of the states that change
	}{
		{"on it", on, map[ListState]ListState{"": ListWaiting, ListNew: ListWaiting, ListBeyond: ListWaiting, ListLeaving: ListWaiting, ListLeft: ListWaiting}},
		{"on it, which grew suddenly", grown, map[ListState]ListState{"": ListAsking, ListNew: ListAsking, ListBeyond: ListWaiting, ListLeaving: ListWaiting, ListLeft: ListWaiting}},
		{"on it, all of which was confirmed", first, map[ListState]ListState{"": ListWaiting, ListNew: ListWaiting, ListBeyond: ListWaiting, ListAsking: ListWaiting, ListLeaving: ListWaiting, ListLeft: ListWaiting}},
		{"not among the first ones", beyond, map[ListState]ListState{"": ListBeyond, ListNew: ListBeyond, ListWaiting: ListBeyond, ListAsking: ListBeyond, ListKept: ListLeaving}},
		{"gone", whole, map[ListState]ListState{ListNew: "", ListBeyond: "", ListWaiting: "", ListAsking: "", ListKept: ListLeaving}},
		{"in a part", part, map[ListState]ListState{"": ListNew}},
		{"in a part of the first import", partOfFirst, map[ListState]ListState{"": ListWaiting, ListNew: ListWaiting, ListBeyond: ListWaiting, ListAsking: ListWaiting, ListLeaving: ListWaiting, ListLeft: ListWaiting}},
		{"not in a part", listFacts{}, nil},
	} {
		for _, state := range listStates {
			want, changes := c.want[state]
			if !changes {
				want = state
			}
			f := c.f
			f.state = state
			if state == "" && !f.on {
				continue // no title at all
			}
			if next, move := nextListed(f); next != want || move != listNothing {
				t.Errorf("%s, %q: %q, %d; want %q", c.name, state, next, move, want)
			}
		}
	}
	for _, c := range []struct {
		on, others, stays bool
		next              ListState
		move              listMove
	}{
		{false, false, false, "", listRelease},
		{true, false, false, ListBeyond, listRelease},
		{false, false, true, ListLeft, listRest},
		{true, false, true, ListLeft, listRest},
		{false, true, true, "", listRelease},
		{true, true, true, ListBeyond, listRelease},
	} {
		if next, move := nextListed(listFacts{state: ListLeaving, locked: true, on: c.on, others: c.others, stays: c.stays}); next != c.next || move != c.move {
			t.Errorf("%+v: %q, %d", c, next, move)
		}
	}
	for _, state := range listStates {
		for n := range 1 << 10 {
			bit := func(i int) bool { return n>>i&1 == 1 }
			f := listFacts{state: state, on: bit(0), counts: bit(1), whole: bit(2), admits: bit(3), imports: bit(4), asks: bit(5), keeps: bit(6), locked: bit(7), others: bit(8), stays: bit(9)}
			next, move := nextListed(f)
			name := fmt.Sprintf("%+v: %q, %d", f, next, move)
			switch {
			case state == ListStopped && (next != ListStopped || move != listNothing):
				t.Error("what a person stopped moved:", name)
			case state != ListStopped && !f.locked && !f.whole && !f.on && (next != state || move != listNothing):
				t.Error("a part of a list let something go:", name)
			case !f.locked && move != listNothing:
				t.Error("a keep was changed without looking:", name)
			case move == listRelease && f.stays && !f.others:
				t.Error("something held went:", name)
			case !f.locked && f.keeps && next == "" && state != "" && state != ListNew && state != ListBeyond && state != ListAsking:
				t.Error("a keep was forgotten:", name)
			}
		}
	}
}

func TestGrewSuddenly(t *testing.T) {
	for _, c := range []struct {
		had, anew int
		want      bool
	}{{0, 20, false}, {0, 21, true}, {100, 25, false}, {100, 26, true}, {1000, 250, false}, {1000, 251, true}, {8, 9, false}} {
		if got := grewSuddenly(c.had, c.anew); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// listsWorld is a store with one list, what its source has, and the leader's part.
type listsWorld struct {
	*showWorld
	svc    Service
	feeder *Lists
	list   List
	has    []core.RatingKey
	part   bool // the source answers in part
	failed error
	addsOn bool
	line   int // seasons in line
	noName map[core.RatingKey]bool
}

func newListsWorld(t *testing.T, c ListChoice, has ...core.RatingKey) *listsWorld {
	t.Helper()
	s, db, clock := newTestStore(t)
	w := &listsWorld{showWorld: &showWorld{t: t, s: s, db: db, clock: clock}, has: has, addsOn: true, noName: map[core.RatingKey]bool{}}
	w.showWorld.list = core.EpisodeList{Show: core.ShowKey(showNumber), Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: 3, Whole: true}}}
	for e := 1; e <= 3; e++ {
		w.showWorld.list.Episodes = append(w.showWorld.list.Episodes, core.ListedEpisode{Key: sxe(1, e), Season: 1, Episode: e, IDs: core.IDs{TMDB: int64(1000 + e)}, AirDate: day(e)})
	}
	w.svc = Service{Store: s, ProfileFor: func(_ context.Context, _ int64, key core.RatingKey) (string, error) {
		if w.noName[key] {
			return "", core.ErrNotFound
		}
		return "HD", nil
	}}
	w.feeder = &Lists{Store: s, Profile: w.svc.ProfileFor, AddsOn: func() bool { return w.addsOn },
		Read: func(_ context.Context, source string) (ListReading, error) {
			if source != "a:1" {
				return ListReading{}, errors.New("another source")
			}
			return ListReading{Titles: w.has, Complete: !w.part}, w.failed
		},
		SeasonsInLine: func(_ context.Context, limit int) (int, error) { return min(w.line, limit), nil }}
	c.Source = "a:1"
	w.list = must(w.svc.SwitchOnList(t.Context(), keeper, c))
	return w
}

// feed does all there is for lists now, and returns how many pieces that were.
func (w *listsWorld) feed() (n int) {
	w.t.Helper()
	for {
		did, _, err := w.feeder.Next(w.t.Context())
		check(w.t, err)
		if !did {
			return n
		}
		n++
	}
}

// other is the one title of a list that has none of a test's: a list without any
// is not believed.
var other = core.MovieKey(99999)

// read has the list read again, and all that follows done.
func (w *listsWorld) read(has ...core.RatingKey) {
	w.t.Helper()
	if w.has = has; len(has) == 0 {
		w.has = []core.RatingKey{other}
	}
	check(w.t, w.s.LookAtList(w.t.Context(), "a:1"))
	w.feed()
}

// finish has every job for a list find nothing and every show looked at.
func (w *listsWorld) finish() {
	w.t.Helper()
	later := ms(w.clock.db.Add(48 * time.Hour))
	w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',wait_until=?,due_at=? WHERE rank=1 AND status='queued'`, later, later)
	w.exec(`UPDATE keep_titles SET look_at=? WHERE look_at IS NOT NULL`, later)
}

// states is what the list says became of its titles.
func (w *listsWorld) states() map[core.RatingKey]ListState {
	w.t.Helper()
	out := map[core.RatingKey]ListState{}
	check(w.t, w.s.each(w.t.Context(), `SELECT title_key,state FROM keep_list_titles`, func(r *sql.Rows) error {
		var key core.RatingKey
		var state ListState
		err := r.Scan(&key, &state)
		if key != other {
			out[key] = state
		}
		return err
	}))
	return out
}

func (w *listsWorld) is(what string, want map[core.RatingKey]ListState) {
	w.t.Helper()
	if got := w.states(); !maps.Equal(got, want) {
		w.t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// keep is the keep of a title, if there is one.
func (w *listsWorld) keep(key core.RatingKey) (Keep, bool) {
	w.t.Helper()
	k, err := w.s.Find(w.t.Context(), key, scopeOf(key), AutoSlot)
	if err != nil && !errors.Is(err, ErrNotFound) {
		w.t.Fatal(err)
	}
	return k, err == nil
}

// hold gives a title a copy.
func (w *listsWorld) hold(key core.RatingKey) {
	w.t.Helper()
	ctx := w.t.Context()
	k, ok := w.keep(key)
	if !ok {
		w.t.Fatal("not kept", key)
	}
	h := must(w.s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashOf(int(key.TMDB()%200) + 20)}))
	w.exec(`UPDATE keep_bindings SET hold_id=?,bound_by='match',ever_held=1,revision=revision+1 WHERE keep_id=?`, h.ID, k.ID)
}

func films(from, n int) (out []core.RatingKey) {
	for i := range n {
		out = append(out, core.MovieKey(int64(from+i)))
	}
	return out
}

// A list of 250 shows and 1,000 films: its rows are there at once, its keeps are
// made a few at a time in its order, and at the end each title is kept once.
func TestListImport(t *testing.T) {
	var has []core.RatingKey
	for i := range 250 {
		has = append(has, films(1000+4*i, 4)...)
		has = append(has, core.ShowKey(int64(5000+i)))
	}
	w := newListsWorld(t, ListChoice{}, has...)
	if did, _, err := w.feeder.Next(t.Context()); !did || err != nil {
		t.Fatal(did, err)
	}
	if n := len(w.states()); n != len(has) {
		t.Fatalf("%d rows after the reading, want %d", n, len(has))
	}
	most, rounds := 0, 0
	for ; len(w.keptInOrder()) < len(has) && rounds < 1000; rounds++ {
		before := len(w.keptInOrder())
		w.feed()
		most = max(most, len(w.keptInOrder())-before)
		if rounds == 3 { // nothing more while that is under way
			w.feed()
			if again := len(w.keptInOrder()); again-before > listAhead {
				t.Errorf("%d more were kept while those before were not done", again-before)
			}
		}
		w.finish()
	}
	if got := w.keptInOrder(); !slices.Equal(got, has) {
		t.Errorf("%d titles kept, not each once and in the list's order", len(got))
	}
	if most > listAhead {
		t.Errorf("%d keeps at a time", most)
	}
	for key, state := range w.states() {
		if state != ListKept {
			t.Fatal(key, state)
		}
	}
	l := must(w.svc.Lists(t.Context(), keeper))[0]
	if l.Titles[ListKept] != len(has) || l.Had != len(has) || l.CompleteAt.IsZero() {
		t.Errorf("%+v", l)
	}
}

// keptInOrder are the titles kept, as they were made.
func (w *listsWorld) keptInOrder() (out []core.RatingKey) {
	w.t.Helper()
	check(w.t, w.s.each(w.t.Context(), `SELECT title_key FROM keep_titles ORDER BY id`, func(r *sql.Rows) error {
		var key core.RatingKey
		err := r.Scan(&key)
		if key != other {
			out = append(out, key)
		}
		return err
	}))
	return out
}

// An import goes on wherever it was cut: one transaction in three is lost here, one
// in five is stored without the leader hearing of it, and after each another server
// leads. The one before writes nothing more.
func TestListImportCut(t *testing.T) {
	ctx := t.Context()
	has := append(films(1, 30), core.ShowKey(1), core.ShowKey(2))
	w := newListsWorld(t, ListChoice{}, has...)
	cut := errors.New("cut")
	n, epoch := 0, int64(1)
	lead := func() *Lists {
		must(w.db.ExecContext(ctx, `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,?,'n',0) ON CONFLICT(id) DO UPDATE SET epoch=excluded.epoch`, epoch))
		l := *w.feeder
		l.Store = w.s.AsLeader("n", epoch)
		return &l
	}
	w.s.commit = func(tx *sql.Tx) error {
		switch n++; {
		case n%3 == 1:
			return errors.Join(tx.Rollback(), cut)
		case n%5 == 0:
			return errors.Join(tx.Commit(), cut)
		}
		return tx.Commit()
	}
	now := lead()
	lost := 0
	for range 400 {
		_, wait, err := now.Next(ctx)
		if errors.Is(err, cut) {
			before := now
			epoch++
			now = lead()
			if did, _, err := before.Next(ctx); did || err != nil && !errors.Is(err, ErrNotLeader) && !errors.Is(err, cut) {
				t.Fatal("the leader before went on:", did, err)
			}
			lost++
		}
		if wait > 0 {
			w.clock.db = w.clock.db.Add(wait)
		}
		w.finish()
	}
	if lost == 0 {
		t.Fatal("nothing was cut")
	}
	if got := w.keptInOrder(); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(has))) {
		t.Errorf("kept %v", got)
	}
	var reasons, jobs, told int
	check(t, w.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_reasons),(SELECT COUNT(*) FROM keep_jobs),(SELECT COUNT(*) FROM keep_history WHERE event='kept')`).Scan(&reasons, &jobs, &told))
	if reasons != 32 || jobs != 30 || told != 32 {
		t.Errorf("%d reasons, %d jobs, %d events", reasons, jobs, told)
	}
}

// What holds back the next titles, and what does not.
func TestListRoom(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(w *listsWorld)
		want int // more are kept
	}{
		{"searched, no release", func(w *listsWorld) {}, listAhead},
		{"adds are off", func(w *listsWorld) { w.addsOn = false }, 0},
		{"no room on the account", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waiting',wait_provider_id='p',wait_account_fp='a' WHERE rank=1`)
		}, 0},
		{"tried again soon", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waiting',due_at=? WHERE rank=1`, ms(w.clock.db.Add(20*time.Minute)))
		}, 0},
		{"waited too long for the account", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='waited-too-long',wait_provider_id='p',wait_account_fp='a',due_at=? WHERE rank=1`, ms(w.clock.db.Add(30*time.Minute)))
		}, 0},
		{"downloading", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET outcome='downloading',due_at=? WHERE rank=1`, ms(w.clock.db.Add(20*time.Minute)))
		}, listAhead},
		{"many seasons in line", func(w *listsWorld) { w.line = 1000 }, 0},
		{"a few seasons in line", func(w *listsWorld) { w.line = listMostlyDone - 1 }, listAhead - listMostlyDone + 1},
		{"half is still to be done", func(w *listsWorld) {
			w.exec(`UPDATE keep_jobs SET status='queued',due_at=0 WHERE id<=10`)
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{}, films(1, 100)...)
			w.feed()
			if n := len(w.keptInOrder()); n != listAhead {
				t.Fatalf("%d at first", n)
			}
			w.finish()
			c.set(w)
			w.feed()
			if n := len(w.keptInOrder()) - listAhead; n != c.want {
				t.Errorf("%d more, want %d", n, c.want)
			}
		})
	}
}

// A title that cannot be kept now is put off and holds up nothing.
func TestListTitlePutOff(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	w.noName[core.MovieKey(1)] = true
	var told int
	for range 10 {
		if _, _, err := w.feeder.Next(t.Context()); err != nil {
			told++
		}
	}
	w.is("one without a name", map[core.RatingKey]ListState{core.MovieKey(1): ListWaiting, core.MovieKey(2): ListKept, core.MovieKey(3): ListKept})
	if told != 1 {
		t.Errorf("told %d times", told)
	}
	if _, wait, err := w.feeder.Next(t.Context()); err != nil || wait != listLookEvery {
		t.Errorf("waits %v, %v", wait, err)
	}
	w.noName = nil
	w.clock.db = w.clock.db.Add(listTitleRetry + time.Second)
	w.feed()
	if w.states()[core.MovieKey(1)] != ListKept {
		t.Error("it is not tried again")
	}
	// A source that cannot be read changes nothing and is asked again.
	w.failed = errors.New("away")
	check(t, w.s.LookAtList(t.Context(), "a:1"))
	if did, _, err := w.feeder.Next(t.Context()); !did || err == nil {
		t.Error(did, err)
	}
	if did, wait, err := w.feeder.Next(t.Context()); did || err != nil || wait != listErrorRetry {
		t.Error(did, wait, err)
	}
}

// Without a profile the list waits, and says so once.
func TestListWithoutProfile(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 10)...)
	profile := ""
	w.feeder.Profile = func(context.Context, int64, core.RatingKey) (string, error) { return profile, nil }
	told := 0
	for range 20 {
		if _, _, err := w.feeder.Next(ctx); err != nil {
			told++
		}
	}
	if l := must(w.svc.Lists(ctx, keeper))[0]; told != 1 || l.Trouble != ListNoProfile || l.Titles[ListWaiting] != 10 {
		t.Errorf("told %d times, %+v", told, l)
	}
	if _, wait, err := w.feeder.Next(ctx); err != nil || wait != listProfileRetry {
		t.Error(wait, err)
	}
	profile = "HD"
	w.clock.db = w.clock.db.Add(listProfileRetry + time.Second)
	w.feed()
	if l := must(w.svc.Lists(ctx, keeper))[0]; l.Trouble != ListFine || l.Titles[ListKept] != 10 {
		t.Errorf("%+v", l)
	}
}

// What a reading does with the titles that are kept, by what it says and by what
// there is of each.
func TestListLeaves(t *testing.T) {
	ctx := t.Context()
	never, held, both, show, empty := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.ShowKey(showNumber), core.ShowKey(77)
	w := newListsWorld(t, ListChoice{}, never, held, both, show, empty)
	w.feed()
	w.finish()
	w.feed()
	w.show, _ = w.keep(show)
	w.exec(`UPDATE keep_titles SET look_at=0 WHERE id=?`, w.show.ID)
	w.pass(20)
	w.hold(held)
	w.hold(both)
	w.hold(sxe(1, 1))
	must(w.svc.Keep(ctx, actor(2, "sources.manage"), both))
	all := map[core.RatingKey]ListState{never: ListKept, held: ListKept, both: ListKept, show: ListKept, empty: ListKept}
	w.is("at first", all)

	w.part = true
	w.read()
	w.is("a part of the list, with nothing in it", all)
	w.part = false
	w.failed = errors.New("away")
	check(t, w.s.LookAtList(ctx, "a:1"))
	_, _, _ = w.feeder.Next(ctx)
	w.failed = nil
	w.is("a reading that failed", all)

	w.read()
	w.is("an empty list", map[core.RatingKey]ListState{held: ListLeft, show: ListLeft})
	if _, ok := w.keep(never); ok {
		t.Error("a film without a copy stays")
	}
	k, _ := w.keep(both)
	if r := must(w.s.Reasons(ctx, k.ID)); !slices.Equal(r, []Reason{{ReasonOwner, "2"}}) {
		t.Error("a person's film:", r)
	}
	// The film that is held: protected as any other, and nothing is done for it.
	f, ok := w.keep(held)
	if !ok || len(activeJobs(t, w.s, f)) != 0 || must(w.s.wanted(ctx, f.ID)) {
		t.Error("the held film", ok, activeJobs(t, w.s, f))
	}
	page := must(w.svc.Title(ctx, keeper, held, Evidence{}))
	if !page.Keeps[0].Left || page.Keeps[0].Rows[0].HoldID == 0 {
		t.Errorf("on the page: %+v", page.Keeps[0])
	}
	if _, err := w.svc.Act(ctx, keeper, held, ActionSearch); !errors.Is(err, ErrNotEligible) {
		t.Error("a search for it:", err)
	}
	// The show keeps what it has, and nothing else of it is kept.
	kept := func() (out []core.RatingKey) {
		check(t, w.s.each(ctx, showKeepsSQL, func(r *sql.Rows) error {
			var x showKeep
			var story string
			err := r.Scan(&x.id, &x.key, &x.profile, &x.listed, &x.held, &story, &x.marked, &x.working)
			out = append(out, x.key)
			return err
		}, showReason(w.show.ID).Source))
		return out
	}
	w.pass(20)
	if got := kept(); !slices.Equal(got, []core.RatingKey{sxe(1, 1)}) {
		t.Error("of the show stay", got)
	}
	w.list2(t)
	w.pass(20)
	if got := kept(); len(got) != 1 {
		t.Error("an episode that came out later:", got)
	}
	e, _ := w.keep(sxe(1, 1))
	if must(w.s.wanted(ctx, e.ID)) {
		t.Error("something may be done for an episode of it")
	}
	if must(w.s.permitted(ctx, Job{KeepID: e.ID, Kind: JobSeason})) {
		t.Error("a season's job may be made")
	}
	// Back on the list it goes on.
	w.read(held, show)
	w.is("back", map[core.RatingKey]ListState{held: ListKept, show: ListKept})
	w.pass(20)
	if got := kept(); len(got) != 4 || !must(w.s.wanted(ctx, e.ID)) {
		t.Error("the show goes on with", got)
	}
	var told string
	check(t, w.s.each(ctx, `SELECT event,list_id,approved_by,actor FROM keep_history WHERE title_key=? ORDER BY id`, func(r *sql.Rows) error {
		var event string
		var list, by, who int64
		err := r.Scan(&event, &list, &by, &who)
		told += fmt.Sprintln(event, list == w.list.ID, by, who)
		return err
	}, held))
	if told != "kept true 1 0\nlist-left true 1 0\nlist-back true 1 0\n" {
		t.Error(told)
	}
}

// list2 adds an episode to the show of the catalogue.
func (w *listsWorld) list2(t *testing.T) {
	t.Helper()
	l := &w.showWorld.list
	l.Episodes = append(l.Episodes, core.ListedEpisode{Key: sxe(1, 4), Season: 1, Episode: 4, IDs: core.IDs{TMDB: 1004}, AirDate: day(4)})
	l.Seasons[0].Count = 4
	w.exec(`UPDATE keep_titles SET look_at=0 WHERE id=?`, w.show.ID)
}

// A person who keeps a show too, before it left its list or after, has it go on as
// any other show.
func TestLeftShowOfAPerson(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(strconv.FormatBool(before), func(t *testing.T) {
			ctx := t.Context()
			show := core.ShowKey(showNumber)
			w := newListsWorld(t, ListChoice{Shows: &Policy{Seasons: []int{1}}}, show)
			w.feed()
			w.show, _ = w.keep(show)
			w.pass(20)
			w.hold(sxe(1, 1))
			press := func() { must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &Policy{All: true})) }
			if before {
				press()
				w.read()
				w.is("a person keeps it too", map[core.RatingKey]ListState{})
			} else {
				w.read()
				w.pass(20)
				var looks, now int64
				check(t, w.db.QueryRowContext(ctx, `SELECT looks FROM keep_titles WHERE id=?`, w.show.ID).Scan(&looks))
				press()
				check(t, w.db.QueryRowContext(ctx, `SELECT looks FROM keep_titles WHERE id=?`, w.show.ID).Scan(&now))
				if now == looks {
					t.Error("nobody looks at the show after the press")
				}
				w.is("left", map[core.RatingKey]ListState{show: ListLeft})
			}
			w.pass(20)
			for e := 1; e <= 3; e++ {
				if k, ok := w.keep(sxe(1, e)); !ok || !must(w.s.wanted(ctx, k.ID)) {
					t.Errorf("episode %d is kept: %v", e, ok)
				}
			}
		})
	}
}

// A list never changes what somebody keeps already.
func TestListWidensNothing(t *testing.T) {
	ctx := t.Context()
	film, show, other := core.MovieKey(1), core.ShowKey(1), core.ShowKey(2)
	w := newListsWorld(t, ListChoice{Shows: &Policy{Future: true}}, film, show, other)
	two := actor(2, "sources.manage")
	person := w.svc
	person.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { return "4K", nil }
	f := must(person.Keep(ctx, two, film))
	s := must(person.KeepShow(ctx, two, show, &Policy{Seasons: []int{2}}))
	w.feed()
	w.finish()
	w.feed()
	for _, was := range []Keep{f, s} {
		now := must(w.s.Get(ctx, was.ID))
		if now.Profile != "4K" || string(now.Monitor) != string(was.Monitor) || now.Revision != was.Revision {
			t.Errorf("was %+v\nis  %+v", was, now)
		}
		if r := must(w.s.Reasons(ctx, was.ID)); len(r) != 2 {
			t.Error(r)
		}
	}
	if n := len(must(w.s.Jobs(ctx, f.ID))); n != 1 {
		t.Errorf("%d jobs", n)
	}
	o, _ := w.keep(other)
	sh := must(w.s.readShow(ctx, o.ID))
	if sh.policy.All || !sh.policy.Future || !sh.policy.Since.Equal(testEpoch) {
		t.Errorf("a new show gets %+v", sh.policy)
	}
	// A request that was approved does: it is the wish of a person.
	must(w.s.Add(ctx, Keep{TitleKey: show, Scope: ScopeShow, Profile: "x"}, Reason{ReasonRequest, "8"}))
	if sh := must(w.s.readShow(ctx, s.ID)); !sh.policy.All || sh.profile != "4K" {
		t.Errorf("after a request: %+v", sh.policy)
	}
}

// What a person stops stays stopped, whatever the list says later.
func TestStopListTitle(t *testing.T) {
	ctx := t.Context()
	two := actor(2, "sources.manage")
	kept, waiting, shared, show := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.ShowKey(showNumber)
	w := newListsWorld(t, ListChoice{}, kept, waiting, shared, show)
	w.noName[waiting] = true
	for range 10 {
		_, _, _ = w.feeder.Next(ctx)
	}
	w.show, _ = w.keep(show)
	w.pass(20)
	w.hold(kept)
	w.hold(sxe(1, 1))
	must(w.svc.Keep(ctx, two, shared))
	if _, err := w.svc.UnkeepTitle(ctx, keeper, kept); !errors.Is(err, ErrNotFound) {
		t.Error("an Unkeep ends only what is the person's:", err)
	}
	if _, err := w.svc.Stop(ctx, actor(4, "sources.view"), kept); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
	for _, key := range []core.RatingKey{kept, waiting, shared, show} {
		still, err := w.svc.Stop(ctx, keeper, key)
		if err != nil || still != (key == shared) {
			t.Error(key, still, err)
		}
		if _, err := w.svc.Stop(ctx, keeper, key); !errors.Is(err, ErrNotFound) {
			t.Error("again:", key, err)
		}
	}
	w.pass(20)
	w.noName = nil
	stopped := map[core.RatingKey]ListState{kept: ListStopped, waiting: ListStopped, shared: ListStopped, show: ListStopped}
	w.clock.db = w.clock.db.Add(listTitleRetry * 2)
	for _, has := range [][]core.RatingKey{w.has, nil, w.has} {
		w.read(has...)
		w.is("a later reading", stopped)
	}
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.feed()
	w.is("the list off and on again", stopped)
	for _, key := range []core.RatingKey{kept, waiting, show, sxe(1, 1)} {
		if _, ok := w.keep(key); ok {
			t.Error("still kept:", key)
		}
	}
	var actors int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_history WHERE title_key=? AND event='stopped' AND actor=1 AND list_id=?`, kept, w.list.ID).Scan(&actors))
	if actors != 1 {
		t.Error("who stopped it is not told")
	}
	// Only a person brings it back, and the list has no part in it.
	k := must(w.svc.Keep(ctx, two, kept))
	w.read(kept)
	if r := must(w.s.Reasons(ctx, k.ID)); !slices.Equal(r, []Reason{{ReasonOwner, "2"}}) {
		t.Error(r)
	}
}

// now is the list as it is stored.
func (w *listsWorld) now() List {
	w.t.Helper()
	return must(w.svc.Lists(w.t.Context(), keeper))[0]
}

// Only whole readings decide. The first import asks nothing, in however many
// readings it comes; what is new later waits for a whole one, and for a yes if there
// is much of it since the last.
func TestListGrowth(t *testing.T) {
	ctx := t.Context()
	first := films(1, 40)
	w := newListsWorld(t, ListChoice{}, first[:10]...)
	w.part = true
	w.feed()
	w.read(first...) // the rest of the import
	if n := w.now().Titles; n[ListKept]+n[ListWaiting] != 40 {
		t.Fatal("a part brings in the first import:", n)
	}
	w.part = false
	w.read(first...)
	w.read(append(films(100, 20), first...)...)
	if n := w.now().Titles; n[ListAsking] != 0 || n[ListKept]+n[ListWaiting] != 60 {
		t.Fatal("20 more:", n)
	}
	// Two different parts of 15 each: shown, and kept by neither.
	has := append(films(100, 20), first...)
	w.part = true
	w.read(append(films(200, 15), has...)...)
	w.read(append(films(215, 15), has...)...)
	if n := w.now().Titles; n[ListNew] != 30 || n[ListAsking] != 0 {
		t.Fatal("two parts:", n)
	}
	w.part = false
	has = append(films(200, 30), has...)
	w.read(has...)
	if n := w.now().Titles; n[ListAsking] != 30 || n[ListNew] != 0 {
		t.Fatal("the whole:", n)
	}
	before := w.now()
	w.read(append(films(300, 40), has...)...)
	if err := w.svc.AnswerList(ctx, keeper, w.list.ID, before.Revision, true); !errors.Is(err, ErrStale) {
		t.Error("an answer to another question:", err)
	}
	has = append(films(300, 40), has...)
	asked := w.now()
	w.read(has...) // ordinary readings go on
	if got := w.now(); got.Revision != asked.Revision || got.Titles[ListAsking] != 70 {
		t.Error(got)
	}
	check(t, w.svc.AnswerList(ctx, keeper, w.list.ID, asked.Revision, true))
	w.read(has...)
	if n := w.now().Titles; n[ListAsking] != 0 || n[ListStopped] != 0 {
		t.Error("after a yes:", n)
	}
	has = append(films(400, 60), has...)
	w.read(has...)
	check(t, w.svc.AnswerList(ctx, keeper, w.list.ID, w.now().Revision, false))
	w.read(has...)
	if n := w.now().Titles; n[ListStopped] != 60 || n[ListAsking] != 0 {
		t.Error("after a no:", n)
	}
}

// The first ones follow the list. Titles that move among them are no growth, and
// neither are those that somebody asked for by raising their number.
func TestListFirst(t *testing.T) {
	ctx := t.Context()
	all := films(1, 100)
	w := newListsWorld(t, ListChoice{First: 30}, append([]core.RatingKey{core.EpisodeKey(1, 1, 1), all[0]}, all...)...)
	w.part = true
	w.feed()
	if n := w.now().Titles; n[ListNew] != 100 || n[ListWaiting]+n[ListKept] != 0 {
		t.Fatal("a part does not say which are the first:", n)
	}
	w.part = false
	w.read(w.has...)
	if n := w.now().Titles; n[ListKept]+n[ListWaiting] != 30 || n[ListBeyond] != 70 {
		t.Fatal(n)
	}
	for range 3 {
		w.finish()
		w.feed()
	}
	w.hold(all[0])
	turned := slices.Clone(all)
	slices.Reverse(turned)
	w.read(turned...)
	n := w.now().Titles
	if n[ListAsking] != 0 || n[ListLeft] != 1 || n[ListLeaving] != 0 || n[ListKept]+n[ListWaiting] != 30 || n[ListBeyond] != 69 {
		t.Error("the other end is first now:", n)
	}
	if _, ok := w.keep(all[1]); ok {
		t.Error("one that nothing is held of, and that fell out, is still kept")
	}
	w.read(append(films(200, 25), turned...)...) // new ones, all among the first
	if n := w.now().Titles; n[ListAsking] != 25 {
		t.Error("25 new ones:", n)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.feed()
	if n := w.now().Titles; n[ListAsking]+n[ListBeyond]+n[ListLeft] != 0 || n[ListKept]+n[ListWaiting] != 125 {
		t.Error("the whole list was asked for:", n)
	}
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", First: 200})) // fewer than all is no more
	w.read(append(films(300, 50), w.has...)...)
	if n := w.now().Titles; n[ListAsking] != 50 {
		t.Error("growth after a choice that asks for no more:", n)
	}
}

// Another order of what is kept is not written; that of what waits counts.
func TestListOrder(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	w.feed()
	turned := films(1, 3)
	slices.Reverse(turned)
	if must(w.s.ReadList(t.Context(), w.now(), ListReading{Titles: turned, Complete: true})) {
		t.Error("another order of what is kept was written")
	}
	w.addsOn = false
	w.read(append(films(1, 3), films(20, 3)...)...)
	next := films(20, 3)
	slices.Reverse(next)
	w.read(append(films(1, 3), next...)...)
	w.addsOn = true
	w.finish()
	w.feed()
	if got := w.keptInOrder(); !slices.Equal(got[len(got)-3:], next) {
		t.Error(got)
	}
}

// A list that had titles and says that it has none is not believed.
func TestListWithoutTitles(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 30)...)
	w.feed()
	before := w.states()
	w.has = nil
	check(t, w.s.LookAtList(ctx, "a:1"))
	if did, _, err := w.feeder.Next(ctx); !did || !errors.Is(err, errListEmpty) {
		t.Error(did, err)
	}
	if got := w.states(); !maps.Equal(got, before) || w.now().Trouble != ListEmpty {
		t.Error(w.now())
	}
	w.read(films(1, 30)...)
	if l := w.now(); l.Trouble != ListFine || l.Titles[ListAsking] != 0 {
		t.Errorf("%+v", l)
	}
	none := newListsWorld(t, ListChoice{})
	none.feed()
	if l := none.now(); l.Trouble != ListFine || l.CompleteAt.IsZero() {
		t.Errorf("a list that never had one: %+v", l)
	}
}

// A reading, a title to be kept and a failure are written only for the list as it
// was when they began.
func TestListVersion(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	during := func() {}
	read := w.feeder.Read
	w.feeder.Read = func(ctx context.Context, source string) (ListReading, error) {
		in, err := read(ctx, source)
		during()
		return in, err
	}
	once := func(do func()) { during = func() { during = func() {}; do() } }
	once(func() {
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", First: 1}))
	})
	if did, _, err := w.feeder.Next(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	w.is("a reading of before", map[core.RatingKey]ListState{})
	w.feed()
	w.is("read again", map[core.RatingKey]ListState{core.MovieKey(1): ListKept, core.MovieKey(2): ListBeyond, core.MovieKey(3): ListBeyond})

	w.failed = errors.New("away")
	check(t, w.s.LookAtList(ctx, "a:1"))
	once(func() { must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"})) })
	if did, _, err := w.feeder.Next(ctx); !did || err == nil {
		t.Fatal(did, err)
	}
	w.failed = nil
	w.feed()
	if n := w.now().Titles; n[ListKept] != 3 {
		t.Error("a failure of before put the new choice off:", n)
	}

	// Somebody tells of a change while the list is read.
	check(t, w.s.LookAtList(ctx, "a:1"))
	once(func() {
		check(t, w.s.LookAtList(ctx, "a:1"))
		w.has = films(1, 4)
	})
	w.feed()
	if n := len(w.states()); n != 4 {
		t.Errorf("the change was lost: %d titles", n)
	}

	profile := w.feeder.Profile
	w.has = films(1, 5)
	check(t, w.s.LookAtList(ctx, "a:1"))
	w.feeder.Profile = func(ctx context.Context, id int64, key core.RatingKey) (string, error) {
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
		return profile(ctx, id, key)
	}
	w.feed()
	if got := w.keptInOrder(); len(got) != 0 {
		t.Error("kept for a list that is off:", got)
	}
}

// A list that is switched off and on again before anything was seen to lets go of
// nothing until it was read.
func TestListOffAndOnBeforeReading(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	w.feed()
	check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
	w.failed = errors.New("away")
	if _, _, err := w.feeder.Next(ctx); err == nil {
		t.Fatal("not read")
	}
	w.feed()
	if n := len(w.keptInOrder()); n != 3 {
		t.Errorf("%d are kept", n)
	}
	w.failed = nil
	w.clock.db = w.clock.db.Add(listErrorRetry + time.Second)
	w.feed()
	if n := w.now().Titles; n[ListKept] != 3 {
		t.Error(n)
	}
}

// A list that is switched off leaves what is held, until that is let go of.
func TestListOff(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{}, films(1, 30)...)
	w.feed()
	w.hold(core.MovieKey(1))
	w.hold(core.MovieKey(2))
	if err := w.svc.SwitchOffList(ctx, actor(4, "sources.view"), w.list.ID); !errors.Is(err, ErrForbidden) {
		t.Error(err)
	}
	for range 2 {
		check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID))
	}
	if got := must(w.s.Get(ctx, must(w.s.Find(ctx, core.MovieKey(5), ScopeTitle, AutoSlot)).ID)); must(w.s.wanted(ctx, got.ID)) {
		t.Error("a title of a list that is off is still wanted before anything was seen to")
	}
	w.read(films(1, 40)...) // of a list that is off nobody asks
	w.is("off", map[core.RatingKey]ListState{core.MovieKey(1): ListLeft, core.MovieKey(2): ListLeft})
	if got := w.keptInOrder(); len(got) != 2 {
		t.Error(got)
	}
	must(w.svc.Keep(ctx, actor(2, "sources.manage"), core.MovieKey(2)))
	if n := must(w.svc.LetGoOfLeft(ctx, keeper, w.list.ID)); n != 2 {
		t.Errorf("let go of %d", n)
	}
	w.is("let go of", map[core.RatingKey]ListState{})
	if got := w.keptInOrder(); !slices.Equal(got, films(2, 1)) {
		t.Error(got)
	}
	l := must(w.svc.SwitchOnList(ctx, actor(2, "sources.manage"), ListChoice{Source: "a:1"}))
	if l.ID != w.list.ID || l.By != 2 || !l.On || !l.CompleteAt.IsZero() {
		t.Errorf("%+v", l)
	}
	w.feed()
	if n := len(w.states()); n != 40 {
		t.Errorf("%d titles after it is on again", n)
	}
}

// While an older server is there nothing is done; without a list nothing is asked.
func TestListsGate(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 3)...)
	asked, known := 0, false
	w.feeder.Known = func(context.Context) (bool, error) { asked++; return known, nil }
	if did, wait, err := w.feeder.Next(t.Context()); did || wait != listErrorRetry || err != nil {
		t.Error(did, wait, err)
	}
	known = true
	if w.feed() != 4 || asked == 0 {
		t.Error("not done after it left")
	}
	s, _, _ := newTestStore(t)
	none := &Lists{Store: s}
	if did, wait, err := none.Next(t.Context()); did || wait != 0 || err != nil {
		t.Error(did, wait, err)
	}
}

// What the feeder asks reads its indexes, with many jobs and titles there.
func TestListsPlans(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, films(1, 1)...)
	ctx := t.Context()
	w.feed()
	for part := range slices.Chunk(films(1000, 10000), 500) {
		var titles, bindings, jobs, rows []any
		for _, key := range part {
			id := int64(key.TMDB()) + 100
			titles = append(titles, id, key, 1, 1)
			bindings = append(bindings, id, key)
			jobs = append(jobs, id, key, 1, 1, "add", "waiting", "no-release", ms(testEpoch.Add(time.Duration(id)*time.Minute)), id%2, 1, 1)
			rows = append(rows, w.list.ID, key, id, []ListState{ListWaiting, ListKept}[id%2], []int64{0, 0, 0, ms(testEpoch) + id}[id%4])
		}
		w.exec(`INSERT INTO keep_titles(id,title_key,created_at,updated_at) VALUES `+values(len(part), 4), titles...)
		w.exec(`INSERT INTO keep_bindings(keep_id,title_key) VALUES `+values(len(part), 2), bindings...)
		w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,outcome,due_at,rank,created_at,updated_at) VALUES `+values(len(part), 11), jobs...)
		w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state,after_at) VALUES `+values(len(part), 5), rows...)
	}
	for _, table := range []string{"keep_jobs", "keep_list_titles", "keep_titles"} {
		w.exec(`ANALYZE ` + table)
	}
	now := ms(testEpoch)
	for _, q := range []planRow{
		{"jobs due", "keep_jobs_rank", listJobsDueSQL, []any{now + 3600_000, now, 20}},
		{"jobs that wait for an account", "keep_jobs_wait_account", listJobsFullSQL(store.DialectOf(w.db)), []any{now, 20}},
		{"shows due", "keep_titles_look", listShowsDueSQL, []any{now, 20}},
		{"leaving", "keep_list_titles_leaving", leavingTitleSQL, []any{now}},
		{"waiting", "keep_list_titles_waiting", waitingTitleSQL, []any{now, now}},
		{"next", "keep_list_titles_after", nextAfterSQL, []any{now}},
	} {
		plan := explain(t, w.db, q.query, q.args)
		if !strings.Contains(plan, q.index) || strings.Contains(plan, "SCAN keep_jobs\n") || strings.Contains(plan, "SCAN keep_list_titles\n") || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "Seq Scan on keep_jobs") || strings.Contains(plan, "Seq Scan on keep_list_titles") {
			t.Errorf("%s does not read %s:\n%s", q.name, q.index, plan)
		}
	}
	if n := must(w.s.listWork(ctx, testEpoch)); n != 1 {
		t.Errorf("%d jobs at work", n)
	}
}

// The leader, the readings and people work on the same titles at once: nobody
// waits for the other in a circle, and nothing that was stopped is kept by the
// list afterwards.
func TestListsAndPeopleAtOnce(t *testing.T) {
	ctx := t.Context()
	has := append(films(1, 12), core.ShowKey(1), core.ShowKey(2))
	w := newListsWorld(t, ListChoice{}, has...)
	two := actor(2, "sources.manage")
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed []error
	run := func(do func(round int, key core.RatingKey) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := range 40 {
				if err := do(round, has[round*5%len(has)]); err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrStale) {
					mu.Lock()
					failed = append(failed, err)
					mu.Unlock()
				}
			}
		}()
	}
	run(func(int, core.RatingKey) error { _, _, err := w.feeder.Next(ctx); return err })
	run(func(round int, _ core.RatingKey) error {
		in := ListReading{Titles: has, Complete: true}
		if round%2 == 0 {
			in.Titles = has[:len(has)/2]
		}
		_, err := w.s.ReadList(ctx, w.now(), in)
		return err
	})
	run(func(_ int, key core.RatingKey) error { _, err := w.svc.Keep(ctx, two, key); return err })
	run(func(round int, key core.RatingKey) error {
		var err error
		if round%4 == 3 {
			_, err = w.svc.Stop(ctx, keeper, key)
		} else {
			_, err = w.svc.unkeep(ctx, two, key, scopeOf(key))
		}
		return err
	})
	wg.Wait()
	if len(failed) > 0 {
		t.Fatal(errors.Join(failed...))
	}
	w.read(has...)
	var wrong int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_list_titles l JOIN keep_titles k ON k.title_key=l.title_key JOIN keep_reasons r ON r.keep_id=k.id
 WHERE l.state='stopped' AND r.reason='list'`).Scan(&wrong))
	if wrong != 0 {
		t.Errorf("%d stopped titles are kept by the list", wrong)
	}
}

// A stop waits for a list before it holds the title, as the leader takes them.
func TestStopLocksListFirst(t *testing.T) {
	film := core.MovieKey(1)
	w := newListsWorld(t, ListChoice{}, film)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	w.feed()
	k, _ := w.keep(film)
	blocker, done := blockedWriter(t, w.db, `SELECT id FROM keep_lists WHERE id=? FOR UPDATE`, w.list.ID, func(ctx context.Context, tx *sql.Tx) error {
		svc := w.svc
		svc.Store = w.s.WithTx(tx)
		_, err := svc.Stop(ctx, keeper, film)
		return err
	})
	var got int64
	if err := blocker.QueryRowContext(t.Context(), `SELECT id FROM keep_titles WHERE id=? FOR UPDATE SKIP LOCKED`, k.ID).Scan(&got); err != nil {
		t.Error("the title was locked before the list:", err)
	}
	check(t, blocker.Rollback())
	check(t, <-done)
	w.is("stopped", map[core.RatingKey]ListState{film: ListStopped})
}

// A title that left its list and is held warns of nothing any more, and nothing is
// at work for it: a film, and the episodes of a show.
func TestLeftWarnsOfNothing(t *testing.T) {
	ctx := t.Context()
	film, show := core.MovieKey(1), core.ShowKey(showNumber)
	w := newListsWorld(t, ListChoice{}, film, show)
	w.feed()
	w.show, _ = w.keep(show)
	w.pass(20)
	w.hold(film)
	for _, key := range []core.RatingKey{sxe(1, 1), sxe(1, 2)} {
		w.hold(key)
		k, _ := w.keep(key)
		must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	}
	// The film's job and the first episode's have failed, the second's is waiting.
	e, _ := w.keep(sxe(1, 2))
	w.exec(`UPDATE keep_jobs SET binding_revision=(SELECT b.revision FROM keep_bindings b WHERE b.keep_id=keep_jobs.keep_id)`)
	w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',due_at=NULL WHERE keep_id<>?`, e.ID)
	var cursor string
	for done := false; !done; {
		var err error
		cursor, done, err = w.s.CheckNeeds(ctx, cursor)
		check(t, err)
	}
	warned := func() (n int) {
		check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_bindings WHERE job_need<>''`).Scan(&n))
		return n
	}
	if n := warned(); n != 2 {
		t.Fatalf("%d titles warn at first", n)
	}
	w.read()
	w.is("left", map[core.RatingKey]ListState{film: ListLeft, show: ListLeft})
	w.pass(20)
	var active int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running','waiting') AND title_key<>?`, other).Scan(&active))
	if n := warned(); n != 0 || active != 0 {
		t.Errorf("%d titles warn, %d jobs are at work", n, active)
	}
	if len(w.keptInOrder()) != 4 {
		t.Error("kept:", w.keptInOrder())
	}
}

// An episode that a person switched on by itself stays wanted when its show has
// left its lists, whether something of the show is held or not: that is the person's
// wish, not the list's. Its work goes on.
func TestChosenEpisodeOfLeftShow(t *testing.T) {
	for _, held := range []bool{true, false} {
		t.Run(strconv.FormatBool(held), func(t *testing.T) {
			ctx := t.Context()
			show := core.ShowKey(showNumber)
			w := newListsWorld(t, ListChoice{}, show)
			w.feed()
			w.show, _ = w.keep(show)
			w.pass(20)
			if held {
				w.hold(sxe(1, 1))
			}
			w.choose(sxe(1, 2), choiceOn)
			chosen, _ := w.keep(sxe(1, 2))
			j := must(w.s.AddJob(ctx, Job{KeepID: chosen.ID, Kind: JobAdd}))
			w.read()
			w.pass(20)
			w.is("left", map[core.RatingKey]ListState{show: ListLeft})
			for n, want := range map[int]struct{ kept, wanted bool }{1: {held, false}, 2: {true, true}, 3: {}} {
				k, kept := w.keep(sxe(1, n))
				if kept != want.kept {
					t.Errorf("episode %d is kept: %v", n, kept)
				}
				if kept && (must(w.s.wanted(ctx, k.ID)) != want.wanted || must(w.s.permitted(ctx, Job{KeepID: k.ID, Kind: JobSeason})) != want.wanted) {
					t.Errorf("episode %d is wanted: %v", n, !want.wanted)
				}
			}
			if j = must(w.s.Job(ctx, j.ID)); !j.active() {
				t.Error("the job of the chosen one ended")
			}
		})
	}
}

// The policy of a show that rests is over: whoever wants it next brings theirs, and
// nothing that is held ends by that. Who edits a show that only lists keep keeps it
// from then on, as their edit says.
func TestLeftShowPolicy(t *testing.T) {
	ctx := t.Context()
	show := core.ShowKey(showNumber)
	one, two := Policy{Seasons: []int{1}}, Policy{Seasons: []int{2}}
	for _, c := range []struct {
		name string
		do   func(w *listsWorld, leave func())
		want Policy // stored at the end
		goes bool   // the held one of season 2 does
	}{
		{"edited, then left", func(w *listsWorld, leave func()) {
			k, _ := w.keep(show)
			must(w.svc.EditShow(ctx, keeper, k.ID, k.Revision, ShowEdit{Policy: &one}))
			leave()
		}, one, true},
		{"left, then edited", func(w *listsWorld, leave func()) {
			leave()
			k, _ := w.keep(show)
			must(w.svc.EditShow(ctx, keeper, k.ID, k.Revision, ShowEdit{Policy: &one}))
		}, one, false},
		{"left, then a person", func(w *listsWorld, leave func()) {
			leave()
			must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &two))
		}, two, false},
		{"edited, left, then a person", func(w *listsWorld, leave func()) {
			k, _ := w.keep(show)
			must(w.svc.EditShow(ctx, keeper, k.ID, k.Revision, ShowEdit{Policy: &one}))
			leave()
			must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &two))
		}, Policy{Seasons: []int{1, 2}}, false},
		{"left, then the same list with another choice", func(w *listsWorld, leave func()) {
			leave()
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1", Shows: &two}))
			w.read(show)
		}, two, false},
		{"a person beside the list, which leaves", func(w *listsWorld, leave func()) {
			must(w.svc.KeepShow(ctx, actor(2, "sources.manage"), show, &one))
			leave()
		}, Policy{All: true}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newListsWorld(t, ListChoice{Shows: &Policy{All: true}}, show)
			l := &w.showWorld.list
			for e := 1; e <= 2; e++ {
				l.Episodes = append(l.Episodes, core.ListedEpisode{Key: sxe(2, e), Season: 2, Episode: e, IDs: core.IDs{TMDB: int64(2000 + e)}, AirDate: day(10 + e)})
			}
			l.Seasons = append(l.Seasons, core.ListedSeason{Season: 2, Count: 2, Whole: true})
			w.feed()
			w.show, _ = w.keep(show)
			w.pass(20)
			w.hold(sxe(1, 1))
			w.hold(sxe(2, 1))
			c.do(w, func() { w.read() })
			w.pass(20)
			for _, key := range []core.RatingKey{sxe(1, 1), sxe(2, 1)} {
				if _, ok := w.keep(key); ok == (c.goes && key.Season() == 2) {
					t.Errorf("the held one of season %d is kept: %t", key.Season(), ok)
				}
			}
			sh := must(w.s.readShow(ctx, w.show.ID))
			if sh.left || sh.narrowed != nil || !reflect.DeepEqual(sh.policy.Policy, c.want.clean()) {
				t.Errorf("left %v, narrowed %v, wants %+v", sh.left, sh.narrowed, sh.policy.Policy)
			}
			for _, at := range [][2]int{{1, 2}, {2, 2}} {
				_, kept := w.keep(sxe(at[0], at[1]))
				if want := c.want.chooses(at[0]); kept != want {
					t.Errorf("the missing one of season %d is kept: %v", at[0], kept)
				}
			}
		})
	}
}

// Every way the last live reason of a title goes and one comes again, with every
// kind of work under way for it.
func TestWantedComesAndGoes(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(1)
	two := actor(2, "sources.manage")
	goes := map[string]func(w *listsWorld){
		"the list has it no more": func(w *listsWorld) { w.read() },
		"the list goes off":       func(w *listsWorld) { check(t, w.svc.SwitchOffList(ctx, keeper, w.list.ID)); w.feed() },
		"a person unkeeps it after the list": func(w *listsWorld) {
			must(w.svc.Keep(ctx, two, film))
			w.read()
			w.exec(`UPDATE keep_list_titles SET state='left' WHERE title_key=?`, film)
			k, _ := w.keep(film)
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,'list',?,1) ON CONFLICT DO NOTHING`, k.ID, strconv.FormatInt(w.list.ID, 10))
			w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(?,?,0,'left') ON CONFLICT DO NOTHING`, w.list.ID, film)
			must(w.svc.UnkeepTitle(ctx, two, film))
		},
	}
	comes := map[string]func(w *listsWorld){
		"the list has it again": func(w *listsWorld) {
			must(w.svc.SwitchOnList(ctx, keeper, ListChoice{Source: "a:1"}))
			w.read(film)
		},
		"a person presses": func(w *listsWorld) { must(w.svc.Keep(ctx, two, film)) },
		"a request": func(w *listsWorld) {
			must(w.s.add(ctx, Keep{TitleKey: film, Profile: "HD"}, Reason{ReasonRequest, "8"}, "b"))
		},
	}
	work := map[string]func(w *listsWorld, k Keep){
		"no work": func(w *listsWorld, k Keep) { w.exec(`DELETE FROM keep_jobs`) },
		"queued":  func(*listsWorld, Keep) {},
		"running": func(w *listsWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='running',owner_node='n',lease_until=?,due_at=NULL`, ms(testEpoch.Add(time.Hour)))
		},
		"waiting for days": func(w *listsWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='waiting',outcome='no-release',adds=3,tried=4,wait_until=?,due_at=?,waiting_since=1`, ms(testEpoch.Add(72*time.Hour)), ms(testEpoch.Add(72*time.Hour)))
		},
		"failed": func(w *listsWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',adds=10,due_at=NULL`)
			check(t, w.s.refreshNeeds(ctx, oneBinding, k.ID, int64(film)))
		},
		"a pick that failed": func(w *listsWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='failed',outcome='exhausted',reason='picked',due_at=NULL`)
			check(t, w.s.refreshNeeds(ctx, oneBinding, k.ID, int64(film)))
		},
		"an add is open": func(w *listsWorld, k Keep) {
			w.exec(`UPDATE keep_jobs SET status='waiting',outcome='downloading',wait_until=?,due_at=?`, ms(testEpoch.Add(time.Hour)), ms(testEpoch.Add(time.Hour)))
			w.exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 SELECT 'd','p','torbox','a','c',?,'keep-new',id,keep_id,title_key,'','','a','authorized',?,?,? FROM keep_jobs`, hashA, ms(testEpoch), ms(testEpoch), ms(testEpoch))
		},
	}
	for way, leave := range goes {
		for kind, busy := range work {
			for _, copies := range []string{"held", "lost", "never"} {
				if copies == "never" && way == "a person unkeeps it after the list" {
					continue // it had ended with the list
				}
				for back, come := range comes {
					t.Run(way+"/"+kind+"/"+copies+"/"+back, func(t *testing.T) {
						w := newListsWorld(t, ListChoice{}, film)
						w.feed()
						k, _ := w.keep(film)
						if copies != "never" {
							w.hold(film)
							w.exec(`UPDATE keep_jobs SET binding_revision=2`)
						}
						if copies == "lost" {
							w.exec(`UPDATE keep_bindings SET hold_id=NULL`)
						}
						busy(w, k)
						leave(w)
						now, kept := w.keep(film)
						if kept != (copies != "never") {
							t.Fatal("kept:", kept)
						}
						var active, warns, open int
						state := func() {
							t.Helper()
							check(t, w.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_jobs j JOIN keep_titles t ON t.id=j.keep_id WHERE j.status IN ('queued','running','waiting') AND t.title_key=?),
 (SELECT COUNT(*) FROM keep_bindings WHERE title_key=? AND job_need<>''),(SELECT COUNT(*) FROM keep_dispatches)`, film, film).Scan(&active, &warns, &open))
						}
						state()
						if active != 0 || warns != 0 || kept && must(w.s.wanted(ctx, now.ID)) || (open == 1) != (kind == "an add is open") {
							t.Fatalf("at rest: %d jobs, %d warnings, %d adds", active, warns, open)
						}
						come(w)
						now, _ = w.keep(film)
						state()
						jobs := activeJobs(t, w.s, now)
						switch {
						case !must(w.s.wanted(ctx, now.ID)) || warns != 0:
							t.Error("not wanted, or it warns")
						case copies == "held":
							if len(jobs) != 0 {
								t.Error("it is held, and a job was made:", jobs)
							}
						case len(jobs) != 1 || jobs[0].Status != JobQueued || jobs[0].Adds != 0 || jobs[0].Tried != 0 || len(jobs[0].Attempts) != 0 || !jobs[0].WaitingSince.IsZero():
							t.Errorf("the work begins with %+v", jobs)
						default:
							if rank, due := w.s.rankNow(t, jobs[0]); !due || rank != map[bool]int{true: 1}[back == "the list has it again"] {
								t.Errorf("rank %d, due %v", rank, due)
							}
						}
					})
				}
			}
		}
	}
}
