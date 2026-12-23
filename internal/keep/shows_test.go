package keep

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func monitorOf(show Keep) Reason {
	return Reason{Reason: ReasonMonitor, Source: strconv.FormatInt(show.ID, 10)}
}

// showOnly reports whether keep id has a show's reason and no other.
func (s *Store) showOnly(ctx context.Context, id int64) (yes bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=? AND `+showOnlySQL+`)`, id).Scan(&yes)
	return yes, err
}

func keptShow(t *testing.T, s *Store, n int64) Keep {
	t.Helper()
	return must(s.Add(t.Context(), Keep{TitleKey: core.ShowKey(n), Scope: ScopeShow, Profile: "4K"}, owner))
}

// byShow has the show keep an episode as a pass does: with an empty binding
// and no job, or beside whoever keeps it already.
func byShow(t *testing.T, s *Store, show Keep, episode int) Keep {
	t.Helper()
	k := must(s.Add(t.Context(), Keep{TitleKey: core.EpisodeKey(show.TitleKey.TMDB(), 1, episode), Profile: "4K"}, monitorOf(show)))
	must(s.db.ExecContext(t.Context(), `INSERT INTO keep_members(show_id,title_key,season,episode,out) VALUES(?,?,1,?,1) ON CONFLICT DO NOTHING`, show.ID, k.TitleKey, episode))
	return k
}

func activeJobs(t *testing.T, s *Store, k Keep) (out []Job) {
	t.Helper()
	for _, j := range must(s.Jobs(t.Context(), k.ID)) {
		if j.active() {
			out = append(out, j)
		}
	}
	return out
}

// Go and SQL give the same answer to who lists a title.
func TestListedRule(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	show := keptShow(t, s, 1)
	monitor, list := monitorOf(show), Reason{Reason: "list", Source: "top"}
	for i, tc := range []struct {
		reasons []Reason
		listed  bool
		show    int64
	}{
		{nil, false, 0}, // no writer leaves one: a keep ends with its last reason
		{[]Reason{owner}, true, 0},
		{[]Reason{list}, true, 0},
		{[]Reason{monitor}, false, show.ID},
		{[]Reason{monitor, owner}, true, show.ID},
		{[]Reason{list, monitor}, true, show.ID},
	} {
		k := keptEpisode(t, s, 1, i+1)
		must(s.db.ExecContext(ctx, `DELETE FROM keep_reasons WHERE keep_id=?`, k.ID))
		for _, r := range tc.reasons {
			k = must(s.add(ctx, Keep{TitleKey: core.EpisodeKey(1, 1, i+1)}, r, ""))
		}
		stored := must(s.Reasons(ctx, k.ID))
		if len(stored) != len(tc.reasons) || Listed(stored) != tc.listed || ShowOf(stored) != tc.show || must(s.showOnly(ctx, k.ID)) != (tc.show != 0 && !tc.listed) {
			t.Errorf("%v: listed %t, show %d, show only %t", stored, Listed(stored), ShowOf(stored), must(s.showOnly(ctx, k.ID)))
		}
	}
	if mine, others := (Principal{ID: 7, Owner: true}).Mine([]Reason{monitor}); mine || others {
		t.Error("a show counts as a person")
	}
}

// An episode only its show keeps is on no list and has no row of one, in
// whichever order the two came to keep it, and stays Ready all along.
func TestShowEpisodeNotListed(t *testing.T) {
	for _, first := range []string{"show", "person"} {
		t.Run(first, func(t *testing.T) {
			w, m := newListWorld(t)
			t.Cleanup(m.Attach(w.s, nil, nil))
			ctx := t.Context()
			svc := Service{Store: w.s, Configured: w.configured}
			film, _ := w.readyFilm(1, "p", "a")
			show := keptShow(t, w.s, 9)
			lists := func(want ...int64) {
				t.Helper()
				w.follow(m)
				w.exact(first)
				walked := must(svc.List(ctx, Principal{Owner: true}, 0, 10, w.evidence()))
				// The show has the place of its own, which only the searched list has.
				both := slices.Sorted(slices.Values(append([]int64{show.ID}, want...)))
				if got := listed(w.query("", "", "", "", 1, 10)); !slices.Equal(slices.Sorted(slices.Values(got)), both) || !slices.Equal(listed(KeptList{Page: walked}), want) {
					t.Fatalf("list %v, walk %v, want %v", got, listed(KeptList{Page: walked}), want)
				}
				var rows int
				check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_list`).Scan(&rows))
				if rows != len(both) {
					t.Fatalf("%d rows, want %d", rows, len(both))
				}
			}
			// Ready by the show alone.
			ready := func(shows int64) {
				t.Helper()
				if h, ok := m.Lookup(core.EpisodeKey(9, 1, 1), AutoSlot); !ok || h.Show != shows {
					t.Fatalf("held %+v %t", h, ok)
				}
			}
			var ep Keep
			if first == "show" {
				ep = byShow(t, w.s, show, 1)
				lists(film.ID)
			}
			ep, _ = w.readyTitle(core.EpisodeKey(9, 1, 1), 2, "p", "a") // by a person
			lists(film.ID, ep.ID)
			byShow(t, w.s, show, 1)
			lists(film.ID, ep.ID)
			ready(show.ID)
			if removed := must(w.s.RemoveReason(ctx, ep.ID, owner)); removed {
				t.Fatal("the show's episode ended")
			}
			lists(film.ID)
			ready(show.ID)
			if page := must(svc.Title(ctx, Principal{Owner: true}, ep.TitleKey, w.evidence())); len(page.Keeps) != 1 || page.Keeps[0].Rows[0].State.Kind != Ready {
				t.Fatalf("its own read %+v", page)
			}
			w.rebuild(m)
			lists(film.ID)
			// A server that knows no such episode lists it.
			must(w.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,state,status) VALUES(?,'ready',5)`, ep.ID))
			w.rebuild(m)
			lists(film.ID)
		})
	}
}

// The walk passes a show's episodes between two listed titles, at any limit.
func TestListWalkPassesShow(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	show := keptShow(t, s, 9)
	var want, got []int64
	for i := 1; i <= 9; i++ {
		if i%4 == 1 {
			want = append(want, must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i))}, owner)).ID)
		} else {
			byShow(t, s, show, i)
		}
	}
	for after := int64(0); ; after = got[len(got)-1] {
		page := must(Service{Store: s}.List(ctx, Principal{Owner: true}, after, 2, Evidence{}))
		for _, k := range page.Keeps {
			got = append(got, k.ID)
		}
		if len(page.Keeps) < 2 {
			break
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("walked %v, want %v", got, want)
	}
	if all := must(s.Page(ctx, 0, 100, Evidence{})); len(all.Keeps) != 9 {
		t.Fatalf("Page reads %d of 9", len(all.Keeps))
	}
}

// A write to an unlisted episode touches no row of the list, not even for a
// moment.
func TestShowEpisodeWritesNoListRow(t *testing.T) {
	w, _ := newListWorld(t)
	if store.DialectOf(w.db) == store.Postgres {
		t.Skip("the trigger is written for SQLite")
	}
	ctx := t.Context()
	show := keptShow(t, w.s, 9)
	must(w.db.ExecContext(ctx, `CREATE TRIGGER no_row BEFORE INSERT ON keep_list BEGIN SELECT RAISE(ABORT,'a row was written'); END`))
	ep := byShow(t, w.s, show, 1)
	key := w.descriptor(1, 101)
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "rel", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: key}))
	w.bind(ep, h, true)
	check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "i", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}}))
	if _, err := w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner); err == nil || !strings.Contains(err.Error(), "a row was written") {
		t.Fatalf("a film writes its row: %v", err)
	}
}

// A person's press on an episode its show keeps starts a search if there
// never was a copy and nothing is at work on it; on any other it is a reason
// and nothing else.
func TestPressOnShowEpisode(t *testing.T) {
	bind := func(t *testing.T, s *Store, k Keep) {
		h := must(s.PutHold(t.Context(), Hold{Protocol: "torrent", ContentKey: hashA}))
		check(t, s.Bind(t.Context(), Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Store, Keep)
		had   int // active jobs before
		want  int
	}{
		{"never held", func(*testing.T, *Store, Keep) {}, 0, 1},
		{"an earlier search failed", func(t *testing.T, s *Store, k Keep) {
			must(s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
		}, 0, 1},
		{"at work", func(t *testing.T, s *Store, k Keep) { must(s.AddJob(t.Context(), Job{KeepID: k.ID, Kind: JobAdd})) }, 1, 1},
		{"held", bind, 0, 0},
		{"held once", func(t *testing.T, s *Store, k Keep) {
			bind(t, s, k)
			check(t, s.Unbind(t.Context(), must(s.Bindings(t.Context(), k.ID))[0]))
		}, 0, 0},
	} {
		for _, door := range []string{"existing", "upsert"} {
			t.Run(tc.name+", "+door, func(t *testing.T) {
				s, _, _ := newTestStore(t)
				ctx := t.Context()
				show := keptShow(t, s, 9)
				k := byShow(t, s, show, 1)
				tc.setup(t, s, k)
				if n := len(activeJobs(t, s, k)); n != tc.had {
					t.Fatalf("%d jobs before", n)
				}
				woken := 0
				defer s.OnChange(func(context.Context) { woken++ })()
				press := func(id int64) Keep {
					if door == "existing" {
						return must(wishes(s).Keep(ctx, actor(id, "sources.manage"), k.TitleKey))
					}
					return must(s.add(ctx, Keep{TitleKey: k.TitleKey, Profile: "HD"}, actor(id, "sources.manage").reason(), "press"))
				}
				got := press(1)
				if got.ID != k.ID || got.Profile != "4K" {
					t.Fatalf("kept as %+v", got)
				}
				jobs := activeJobs(t, s, k)
				if len(jobs) != tc.want || woken != 1 {
					t.Fatalf("%d jobs, want %d; %d wakes", len(jobs), tc.want, woken)
				}
				if tc.want > tc.had && (jobs[0].Kind != JobAdd || jobs[0].Batch == "" || jobs[0].KeepRevision != k.Revision) {
					t.Fatalf("job %+v", jobs[0])
				}
				press(2)
				if again := activeJobs(t, s, k); len(again) != len(jobs) || len(jobs) > 0 && again[0].ID != jobs[0].ID {
					t.Fatalf("the next person's press: %+v", again)
				}
			})
		}
	}
}

// What was started for people belongs to them. A press on an episode only its
// show keeps does as Search would: it never replaces a pick, and leaves work
// that goes on alone. When the last person leaves, whatever was started ends,
// in any state, and its warning goes with it; whoever stays keeps it.
func TestWhatWasStartedForPeople(t *testing.T) {
	request := Reason{Reason: ReasonRequest, Source: "8"}
	hour := testEpoch.Add(time.Hour)
	pick := Pick{Version: 1, Source: "ix", Release: "rel", Content: hashA}.Encode()
	for _, tc := range []struct {
		name  string
		job   Job
		ends  bool    // when the last person leaves
		press [2]bool // a press starts a search: after a search, after a pick
	}{
		{"queued", Job{}, true, [2]bool{}},
		{"running", Job{Status: JobRunning, OwnerNode: "a", LeaseUntil: hour}, true, [2]bool{}},
		{"waiting", Job{Status: JobParked, Outcome: JobWaiting, WaitUntil: hour}, true, [2]bool{}},
		{"stopped, warning", Job{Status: JobParked, Outcome: JobExhausted, WaitUntil: Passive, Park: ParkPermanent}, true, [2]bool{}},
		{"failed, warning", Job{Status: JobFailed, Outcome: JobExhausted}, true, [2]bool{true, false}},
		{"done", Job{Status: JobDone}, false, [2]bool{true, true}},
		{"cancelled", Job{Status: JobCancelled}, false, [2]bool{true, true}},
	} {
		for kind, reason := range []string{"", ReasonPicked} {
			start := func(t *testing.T) (*Store, *sql.DB, Keep, Keep, Job) {
				s, db, _ := newTestStore(t)
				show := keptShow(t, s, 9)
				k := byShow(t, s, show, 1)
				j := tc.job
				j.KeepID, j.Kind, j.Reason = k.ID, JobAdd, reason
				if reason != "" {
					j.ResumeRelease = pick
				}
				return s, db, show, k, must(s.AddJob(t.Context(), j))
			}
			name := fmt.Sprintf("%s %s", tc.name, reason)
			t.Run("leave, "+name, func(t *testing.T) {
				s, db, show, k, j := start(t)
				ctx := t.Context()
				// Beside the show from here on, with the job as it is.
				for i, r := range []Reason{owner, request} {
					must(db.ExecContext(ctx, `INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,?)`, k.ID, r.Reason, r.Source, i))
				}
				must(s.RemoveReason(ctx, k.ID, request))
				if got := must(s.Job(ctx, j.ID)); got.Status != j.Status || got.Revision != j.Revision {
					t.Fatalf("a person still keeps it: %+v", got)
				}
				woken := 0
				defer s.OnChange(func(context.Context) { woken++ })()
				removed, deleted, err := s.removeReason(ctx, k.ID, owner)
				if err != nil || removed || !deleted || woken != 1 {
					t.Fatalf("removed %t, deleted %t, %d wakes, %v", removed, deleted, woken, err)
				}
				got := must(s.Job(ctx, j.ID))
				if tc.ends && (got.Status != JobCancelled || got.Park != "" || got.OwnerNode != "" || got.Revision != j.Revision+1) || !tc.ends && got.Revision != j.Revision {
					t.Fatalf("job %+v", got)
				}
				if warned, _ := must3(s.Attention(ctx)); warned {
					t.Error("it still warns")
				}
				if _, picked := must3(s.latestPick(ctx, k.ID, k.TitleKey)); picked {
					t.Error("the pick is still there")
				}
				checkDue(t, db, name)
				checkNeeds(t, s)
				if j.active() {
					if _, err := s.UpdateJob(ctx, j); err == nil {
						t.Error("its worker goes on")
					}
				}
				must(s.RemoveReason(ctx, k.ID, monitorOf(show)))
				if _, err := s.Get(ctx, k.ID); err == nil {
					t.Error("kept by nobody")
				}
			})
			t.Run("press, "+name, func(t *testing.T) {
				s, _, _, k, j := start(t)
				ctx := t.Context()
				before, _ := must3(s.Attention(ctx))
				must(wishes(s).Keep(ctx, actor(1, "sources.manage"), k.TitleKey))
				if got := must(s.Job(ctx, j.ID)); got.Status != j.Status || got.Revision != j.Revision {
					t.Fatalf("the press changed the job: %+v", got)
				}
				jobs := must(s.Jobs(ctx, k.ID))
				if started := len(jobs) > 1; started != tc.press[kind] {
					t.Fatalf("started %t, want %t", started, tc.press[kind])
				}
				if after, _ := must3(s.Attention(ctx)); after != (before && !tc.press[kind]) {
					t.Errorf("warns %t, before the press %t", after, before)
				}
			})
		}
	}
}

// Open consoles hear of it when an episode only its show keeps begins to warn
// and when it stops, although it has no row on the list.
func TestShowEpisodeWarningIsTold(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	k := byShow(t, w.s, keptShow(t, w.s, 9), 1)
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	heard := 0
	defer w.s.OnListChange(func() { heard++ })()
	update := func(want int, change func()) {
		t.Helper()
		change()
		j = must(w.s.UpdateJob(ctx, j))
		if heard != want {
			t.Fatalf("%d changes heard, want %d", heard, want)
		}
	}
	update(0, func() { j.Tried++ })
	update(1, func() { j.Status, j.Outcome, j.WaitUntil, j.Park = JobParked, JobExhausted, Passive, ParkPermanent })
	update(1, func() { j.Tried++ })
	update(2, func() { j.Status, j.Outcome, j.WaitUntil, j.Park = JobQueued, JobNone, time.Time{}, "" })
}

// An add that is open when the last person leaves is settled like one whose
// title was given up: what arrives is on the account and bound to nothing.
func TestOpenAddWhenLastPersonLeaves(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	j, d := openAdd(t, s, clock, 1)
	show := keptShow(t, s, 9)
	must(s.Add(ctx, Keep{TitleKey: j.TitleKey}, monitorOf(show)))
	must(s.RemoveReason(ctx, j.KeepID, owner))
	clock.db = clock.db.Add(DispatchSendBound + DispatchReadAfter + time.Second)
	dec, err := s.SettleDispatch(ctx, leader, Settlement{DispatchID: d.ID, Claim: strongClaim(d, "T1"), Reading: complete(clock.db, ItemUsable, "T1")}, park)
	if err != nil {
		t.Fatalf("%+v %v", dec, err)
	}
	if _, open := openRow(t, db, d.ID); open {
		t.Fatal("the add is still open")
	}
	if b := must(s.Bindings(ctx, j.KeepID)); len(b) != 1 || b[0].HoldID != 0 {
		t.Fatalf("bound %+v", b)
	}
}

// That a title was held outlives the copy, also for one bound before this was
// recorded.
func TestEverHeld(t *testing.T) {
	db := must(store.OpenMemory(store.WithMigrationCeiling(t.Context(), map[string]int{"keep": everHeldStep - 1})))
	t.Cleanup(func() { db.Close() })
	s := fixedStore(db)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashA}))
	bind := func(n int) Keep {
		k := keptEpisode(t, s, 1, n)
		check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
		return k
	}
	before := bind(1)
	check(t, migrateKeep(t, db, everHeldStep)) // the indexes are still to come
	never, after := keptEpisode(t, s, 1, 2), bind(3)
	var written bool
	check(t, db.QueryRowContext(ctx, `SELECT ever_held=1 FROM keep_bindings WHERE keep_id=?`, after.ID).Scan(&written))
	if !written {
		t.Fatal("a bind did not record it")
	}
	for _, tc := range []struct {
		name string
		k    Keep
		held bool
	}{{"bound before", before, true}, {"never bound", never, false}, {"bound after", after, true}} {
		for _, step := range []string{"now", "unbound"} {
			var held bool
			check(t, db.QueryRowContext(ctx, `SELECT hold_id IS NOT NULL OR ever_held=1 FROM keep_bindings WHERE keep_id=?`, tc.k.ID).Scan(&held))
			if held != tc.held {
				t.Errorf("%s, %s: ever held %t", tc.name, step, held)
			}
			check(t, s.Unbind(ctx, must(s.Bindings(ctx, tc.k.ID))[0]))
		}
	}
}

// The column is there, and counts as there, before the server listens; the
// indexes are built after it.
func TestShowSteps(t *testing.T) {
	seen := 0
	for _, m := range store.MigrationScripts(map[string]int{"keep": everHeldStep - 1}) {
		switch {
		case m.Component != "keep":
		case m.Version == everHeldStep:
			seen++
			if m.IndexOnly || m.PostgresDeferred || len(m.Statements) != 1 || len(m.Postgres) != 1 {
				t.Errorf("%+v", m)
			}
		case m.Version == showReasonsStep:
			seen++
			if !m.IndexOnly || len(m.Postgres) != 0 {
				t.Errorf("%+v", m)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("%d of the two steps", seen)
	}
}

// Until the index of the shows' reasons is built nothing asks for them: it
// would take reading everybody's.
func TestAttentionBeforeShowIndex(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
	must(db.ExecContext(ctx, `UPDATE schema_migrations SET component='pending' WHERE component='keep' AND version=?`, showReasonsStep))
	st := *s
	asked := 0
	st.db = countRows{s.db, anyShowEpisodeSQL, &asked}
	if got := must(st.attentionPlaces(ctx, 0, 0, 10)); len(got) != 1 || asked != 0 {
		t.Fatalf("%d places, asked %d times", len(got), asked)
	}
	must(db.ExecContext(ctx, `UPDATE schema_migrations SET component='keep' WHERE component='pending'`))
	if must(st.attentionPlaces(ctx, 0, 0, 10)); asked != 1 {
		t.Fatalf("asked %d times once it is built", asked)
	}
}

// countRows counts how often query is asked for its one row.
type countRows struct {
	querier
	query string
	n     *int
}

func (q countRows) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if query == q.query {
		*q.n++
	}
	return q.querier.QueryRowContext(ctx, query, args...)
}

// On the attention list a show is one entry, in the place of its own keep,
// for the episodes nobody else keeps; a person's is an entry of its own.
// Every page size gives the same list.
func TestAttentionGroupsShow(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	fail := func(k Keep) Keep {
		must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}))
		return k
	}
	film := func(n int64) Keep { return fail(must(s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))) }
	early := fail(keptEpisode(t, s, 7, 1)) // kept by a person before its show
	one, quiet, two, gone := keptShow(t, s, 7), keptShow(t, s, 8), keptShow(t, s, 9), keptShow(t, s, 10)
	must(s.Add(ctx, Keep{TitleKey: early.TitleKey}, monitorOf(one)))
	between := film(1)
	rep := fail(byShow(t, s, one, 2))
	fail(byShow(t, s, one, 3))
	byShow(t, s, one, 4)
	byShow(t, s, quiet, 1)
	alone := fail(byShow(t, s, two, 1))
	last := film(2)
	fail(byShow(t, s, gone, 1))
	must(db.ExecContext(ctx, `DELETE FROM keep_titles WHERE id=?`, gone.ID)) // as an older server would
	type entry struct {
		keep, row int64
		warnings  int
	}
	want := []entry{{early.ID, early.ID, 0}, {one.ID, rep.ID, 2}, {two.ID, alone.ID, 1}, {between.ID, between.ID, 0}, {last.ID, last.ID, 0}}
	if jobs, _ := must3(s.Attention(ctx)); !jobs {
		t.Fatal("no signal")
	}
	// The owner is told of the same things.
	now, _ := must3(s.alertsNow(ctx, nil))
	for _, w := range want {
		kind := AlertTitles
		if w.warnings > 0 {
			kind = alertShow
		}
		if n := now[alertThing{kind, titleRef(must(s.Get(ctx, w.keep)).TitleKey, AutoSlot)}]; n == nil || n.first.keep != w.row || n.count != max(w.warnings, 1) {
			t.Errorf("told of %d: %+v", w.keep, n)
		}
	}
	if len(now) != len(want) {
		t.Errorf("told of %d things, want %d", len(now), len(want))
	}
	svc := Service{Store: s}
	for size := 1; size <= len(want)+1; size++ {
		var got []entry
		after, title := int64(0), core.RatingKey(0)
		for {
			page := must(svc.Attention(ctx, Principal{Owner: true}, after, title, size, Evidence{}))
			for _, k := range page.Keeps {
				if len(k.Rows) != 1 || len(k.Reasons) == 0 || (k.Scope == ScopeShow) != (k.Warnings > 0) {
					t.Fatalf("size %d: %+v", size, k)
				}
				got = append(got, entry{k.ID, k.Rows[0].KeepID, k.Warnings})
			}
			for i, r := range must(s.AttentionPage(ctx, after, title, size, Evidence{})) {
				if want := (entry{r.Keep, r.KeepID, r.Warnings}); got[len(got)-len(page.Keeps)+i] != want {
					t.Fatalf("size %d: the store has %v", size, want)
				}
			}
			if n := len(page.Keeps); n > 0 {
				after, title = page.Keeps[n-1].ID, page.Keeps[n-1].Rows[0].TitleKey // as the API's next
			}
			if len(page.Keeps) < size {
				break
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("size %d: %v, want %v", size, got, want)
		}
	}
}

// One key reads all of a show's episodes again, past the limit for single
// keeps and without a read of everything: those the record has of it, also one
// a person goes on keeping, and those its reasons name now.
func TestMirrorShow(t *testing.T) {
	w, m := newListWorld(t)
	t.Cleanup(m.Attach(w.s, nil, nil))
	ctx := t.Context()
	show, other := keptShow(t, w.s, 9), keptShow(t, w.s, 8)
	const episodes = mirrorPage + 10
	key := func(n int) core.RatingKey { return core.EpisodeKey(9, 1, n) }
	film, _ := w.readyFilm(1000, "p", "a")
	elsewhere, _ := w.readyTitle(core.EpisodeKey(8, 1, 1), 1001, "p", "a")
	byShow(t, w.s, other, 1)
	for n := 1; n <= episodes; n++ {
		k, _ := w.readyTitle(key(n), n, "p", "a")
		byShow(t, w.s, show, n)
		if n > 2 { // two of them a person keeps as well
			must(w.s.RemoveReason(ctx, k.ID, owner))
		}
	}
	w.rebuild(m)
	w.agrees("built", m)
	// The show gives up the first, the second and the third; the last is new.
	exec := func(q string, args ...any) { must(w.db.ExecContext(ctx, q, args...)) }
	source := monitorOf(show).Source
	of := `(SELECT id FROM keep_titles WHERE scope='title' AND title_key=?)`
	exec(`DELETE FROM keep_reasons WHERE reason='monitor' AND source=? AND keep_id IN (SELECT id FROM keep_titles WHERE title_key<=?)`, source, key(3))
	exec(`DELETE FROM keep_titles WHERE title_key=?`, key(3))
	late, _ := w.readyTitle(key(episodes+1), 500, "p", "a")
	settle(t, m, w.s) // the record has it, as a person's
	exec(`UPDATE keep_reasons SET reason='monitor',source=? WHERE keep_id=`+of, source, late.TitleKey)
	exec(`UPDATE keep_titles SET profile='HD' WHERE title_key>?`, key(3))
	m.list.full, m.list.ids = false, map[int64]bool{}

	check(t, w.s.tx(ctx, func(tx *sql.Tx) error { return w.s.evidence(ctx, tx, EvidenceShow(show.ID)) }))
	for _, k := range []core.RatingKey{key(1), key(3), key(10)} {
		if _, ok := m.Lookup(k, AutoSlot); ok {
			t.Errorf("%d answers before it was read again", k)
		}
	}
	for _, k := range []Keep{film, elsewhere} {
		if _, ok := m.Lookup(k.TitleKey, AutoSlot); !ok {
			t.Errorf("%d misses for another show", k.TitleKey)
		}
	}
	if n := queued(m); n != 1 {
		t.Fatalf("%d keys queued", n)
	}
	// Entries that miss because of the show ask for the show, not one by one.
	m.repair(m.snap.Load())
	if n := queued(m); n != 2 {
		t.Fatalf("%d keys queued after a repair", n)
	}
	full, err := m.reload(ctx, w.s)
	if err != nil || full {
		t.Fatalf("full read %t, %v", full, err)
	}
	w.agrees("read again", m)
	for n := 1; n <= episodes+1; n++ {
		h, ok := m.Lookup(key(n), AutoSlot)
		if ok != (n != 3) || ok && (h.Show == show.ID) != (n > 3) || ok && n > 3 && h.Profile != "HD" {
			t.Errorf("episode %d: %+v %t", n, h, ok)
		}
	}
	// Of all these only the two a person keeps and the show itself are the list's.
	if m.list.full || len(m.list.ids) != 3 || !m.list.ids[show.ID] {
		t.Errorf("the list is to read %v (full %t)", m.list.ids, m.list.full)
	}
}

// Shows add a cell each and no more: keyed reads stay keyed.
func TestMirrorShowCells(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "cred", "a")
	m := w.mirror()
	for n := 1; n <= mirrorKeyedLimit+10; n++ {
		k, _ := w.readyTitle(core.EpisodeKey(int64(n), 1, 1), n, "p", "a")
		must(w.s.Add(t.Context(), Keep{TitleKey: k.TitleKey, Profile: "4K"}, monitorOf(keptShow(t, w.s, int64(n)))))
	}
	m.needFull.Store(true)
	reloadOnce(t, m, w.s)
	if s := m.snap.Load(); s.overgrown() || len(s.showCells) != mirrorKeyedLimit+10 {
		t.Fatal(fmt.Sprint(s.cellCount(), " cells for ", len(s.entries), " entries"))
	}
}
