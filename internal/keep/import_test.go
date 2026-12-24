package keep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
)

// Which episode here one there is: by its TVDB id, else by its number and the day it came
// out, both. Nothing is guessed, and no episode here is two there.
func TestImportedEpisodes(t *testing.T) {
	out := func(s string) time.Time { return must(time.Parse(time.DateOnly, s)) }
	list := []core.ListedEpisode{
		{Season: 1, Episode: 1, IDs: core.IDs{TVDB: 101}, AirDate: out("2020-01-01")},
		{Season: 1, Episode: 2, IDs: core.IDs{TVDB: 102}, AirDate: out("2020-01-08")},
		{Season: 1, Episode: 3, AirDate: out("2020-01-15")},
		{Season: 0, Episode: 1, IDs: core.IDs{TVDB: 11}, AirDate: out("2019-12-01")},
		{Season: 2, Episode: 1},
	}
	for _, tc := range []struct {
		name string
		from []ImportEpisode
		want []int
	}{
		{"by its id", []ImportEpisode{{TVDB: 101, Season: 1, Episode: 1}}, []int{0}},
		{"by its id under another number", []ImportEpisode{{TVDB: 102, Season: 5, Episode: 9}}, []int{1}},
		{"a special", []ImportEpisode{{TVDB: 11, Season: 0, Episode: 1}}, []int{3}},
		{"another id at the number", []ImportEpisode{{TVDB: 999, Season: 1, Episode: 1, Aired: "2020-01-01"}}, []int{-1}},
		{"no id there", []ImportEpisode{{Season: 1, Episode: 2, Aired: "2020-01-08"}}, []int{1}},
		{"no id here", []ImportEpisode{{TVDB: 103, Season: 1, Episode: 3, Aired: "2020-01-15"}}, []int{2}},
		{"no id, another day", []ImportEpisode{{Season: 1, Episode: 2, Aired: "2020-01-09"}}, []int{-1}},
		{"no id, another number", []ImportEpisode{{Season: 1, Episode: 4, Aired: "2020-01-08"}}, []int{-1}},
		{"no id, no day there", []ImportEpisode{{Season: 1, Episode: 2}}, []int{-1}},
		{"no id, no day here", []ImportEpisode{{Season: 2, Episode: 1, Aired: "2021-01-01"}}, []int{-1}},
		{"two for one", []ImportEpisode{{TVDB: 101, Season: 1, Episode: 1}, {Season: 1, Episode: 1, Aired: "2020-01-01"}}, []int{0, -1}},
	} {
		if got := importedEpisodes(tc.from, list); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func importFilm(item int) ImportItem {
	return ImportItem{Item: item, ArrProfile: 4, ImportTitle: ImportTitle{Name: "A Film", IDs: core.IDs{TMDB: int64(item)}, Wanted: true}}
}

// importsOf is a turn for films that are on no account.
func importsOf(s *Store) *Imports {
	return &Imports{Store: s, Forget: func() {}, Prepare: func(context.Context) {}, Profile: wishes(s).ProfileFor,
		Resolve: func(_ context.Context, _ bool, ids core.IDs) (core.RatingKey, error) {
			return core.MovieKey(ids.TMDB), nil
		},
		Read: func(_ context.Context, _ string, _ int, t ImportTitle) (ImportTitle, error) { return t, nil }}
}

func turnImports(t *testing.T, i *Imports) (wait time.Duration) {
	t.Helper()
	for did := true; did; {
		var err error
		did, wait, err = i.Next(t.Context())
		check(t, err)
	}
	return wait
}

// Who may do what with an import, and when.
func TestImportSteps(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	known := false
	svc.ImportKnown = func(context.Context) (bool, error) { return known, nil }
	svc.KnownProfile = func(name string) bool { return name == "Best" }
	is := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) || want == nil && err != nil {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	summary := func() ImportSummary { t.Helper(); return must(svc.Import(ctx, keeper, "one")) }
	items := []ImportItem{importFilm(1), importFilm(2)}

	is(svc.BeginImport(ctx, keeper, "one", items), ErrPending)
	known = true
	is(svc.BeginImport(ctx, Principal{ID: 3, Role: admins.Role{Permissions: []string{"sources.view"}}}, "one", items), ErrForbidden)
	_, err := svc.Import(ctx, keeper, "one")
	is(err, ErrNotFound)
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}), ErrNotFound)

	is(svc.BeginImport(ctx, keeper, "one", items), nil)
	if sum := summary(); sum.Titles != 2 || sum.Read != 0 || sum.Ready || sum.Running {
		t.Fatalf("begun: %+v", sum)
	}
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}), ErrImportUnread)
	turnImports(t, turn)
	if sum := summary(); sum.Read != 2 || !sum.Ready || sum.Films != 2 || sum.Profiles[4] != 2 {
		t.Fatalf("read: %+v", sum)
	}
	// Read again what was not confirmed: the server has one more by now.
	is(svc.BeginImport(ctx, keeper, "one", append(items, importFilm(3))), nil)
	turnImports(t, turn)
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Profiles: map[int]string{4: "None"}}), ErrImportProfile)
	if len(must(s.List(ctx))) != 0 {
		t.Fatal("kept before the confirmation")
	}
	is(svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{Profiles: map[int]string{4: "Best"}}), nil)
	if sum := summary(); !sum.Running || sum.Ready || sum.Titles != 3 {
		t.Fatalf("confirmed: %+v", sum)
	}
	is(svc.BeginImport(ctx, keeper, "one", items), ErrImporting)
	is(svc.BeginImport(ctx, keeper, "two", items), nil) // another server's own
	is(svc.StopImport(ctx, keeper, "two"), nil)
	// One piece, and then it is stopped: that title stays.
	if did, _, err := turn.Next(ctx); !did || err != nil {
		t.Fatal(did, err)
	}
	is(svc.StopImport(ctx, keeper, "one"), nil)
	turnImports(t, turn)
	kept := must(s.List(ctx))
	if len(kept) != 1 || kept[0].TitleKey != core.MovieKey(1) || kept[0].Profile != "Best" {
		t.Fatalf("kept %+v", kept)
	}

	// Never confirmed, it is forgotten after a week.
	is(svc.BeginImport(ctx, keeper, "one", items), nil)
	turnImports(t, turn)
	clock.db = clock.db.Add(importForget - time.Hour)
	turnImports(t, turn)
	if !summary().Ready {
		t.Fatal("forgotten too soon")
	}
	clock.db = clock.db.Add(2 * time.Hour)
	turnImports(t, turn)
	_, err = svc.Import(ctx, keeper, "one")
	is(err, ErrNotFound)
}

// A title nobody here can tell is left out and named: at once if there is none by its
// ids, and after three tries if nobody answers.
func TestImportUnknownTitle(t *testing.T) {
	for _, tc := range []struct {
		err   error
		why   ImportProblem
		asked int
	}{{core.ErrNotFound, ImportUnknown, 1}, {core.ErrSourceUnavailable, ImportUnread, importTries}} {
		s, _, clock := newTestStore(t)
		ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
		asked := 0
		turn.Resolve = func(context.Context, bool, core.IDs) (core.RatingKey, error) { asked++; return 0, tc.err }
		check(t, svc.BeginImport(ctx, keeper, "one", []ImportItem{importFilm(1)}))
		var sum ImportSummary
		for range 20 {
			if sum = must(svc.Import(ctx, keeper, "one")); sum.Ready {
				break
			}
			_, wait, _ := turn.Next(ctx)
			clock.db = clock.db.Add(wait)
		}
		if !sum.Ready || len(sum.Unknown) != 1 || sum.Unknown[0].Name != "A Film" || sum.Unknown[0].Why != tc.why || sum.Films != 0 {
			t.Fatalf("%v: %+v", tc.err, sum)
		}
		check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
		if _, err := svc.Import(ctx, keeper, "one"); !errors.Is(err, ErrNotFound) || asked != tc.asked {
			t.Error(err, asked)
		}
	}
}

// Beside a server that does not know imports yet the leader does nothing of one.
func TestImportOlderServer(t *testing.T) {
	s, _, _ := newTestStore(t)
	svc, turn, known := wishes(s), importsOf(s), false
	turn.Known = func(context.Context) (bool, error) { return known, nil }
	check(t, svc.BeginImport(t.Context(), keeper, "one", []ImportItem{importFilm(1)}))
	if did, wait, err := turn.Next(t.Context()); did || wait != importWait || err != nil {
		t.Fatal(did, wait, err)
	}
	if sum := must(svc.Import(t.Context(), keeper, "one")); sum.Read != 0 {
		t.Fatalf("%+v", sum)
	}
	known = true
	turnImports(t, turn)
	if !must(svc.Import(t.Context(), keeper, "one")).Ready {
		t.Error("it does not go on")
	}
}

// Films that are on no account are kept while there is little to do, not all at once,
// and what a person presses is found before them.
func TestImportGivesMissingTitlesTime(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx, svc, turn := t.Context(), wishes(s), importsOf(s)
	var items []ImportItem
	for n := range 50 {
		items = append(items, importFilm(n+1))
	}
	check(t, svc.BeginImport(ctx, keeper, "one", items))
	turnImports(t, turn)
	check(t, svc.ConfirmImport(ctx, keeper, "one", ImportConfirm{}))
	if wait := turnImports(t, turn); wait <= 0 {
		t.Error("it does not come back by itself")
	}
	if n := len(must(s.List(ctx))); n != listAhead {
		t.Fatalf("%d kept at once", n)
	}
	clock.db = clock.db.Add(time.Second)
	pressed := must(svc.Keep(ctx, keeper, core.MovieKey(1000)))
	if due := must(s.DueJobs(ctx, 5)); len(due) == 0 || due[0].KeepID != pressed.ID {
		t.Errorf("%+v, not %d first", due, pressed.ID)
	}
	for range 10 {
		must(turn.Store.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL WHERE status<>'done'`))
		turnImports(t, turn)
	}
	if n := len(must(s.List(ctx))); n != 51 {
		t.Errorf("%d kept in the end", n)
	}
}

// Nothing is searched for a show that an import has just kept, until its copies are bound:
// not for what is missing, in line or due, and other shows go on.
func TestSeasonsPassOverAnImport(t *testing.T) {
	h := newHousehold(t)
	h.keep(1, 2, 2)
	h.keep(2, 2)
	must(h.db.ExecContext(t.Context(), `INSERT INTO keep_imports(source,item,title_key,by_id,step,detail,created_at) VALUES('one',1,?,1,?,'{}',0)`, core.ShowKey(1), ImportKept))
	run := func() {
		for range 200 {
			did, wait, err := h.seasons.Next(t.Context())
			check(t, err)
			if !did && h.jobs() == 0 {
				if wait <= 0 || wait > time.Hour {
					return
				}
				at := h.clock.db.Add(wait)
				h.clock.db, h.clock.t = at, at
			}
		}
	}
	run()
	if !slices.Equal(h.searches, []string{"2/1"}) {
		t.Fatalf("searched %v", h.searches)
	}
	must(h.db.ExecContext(t.Context(), `DELETE FROM keep_imports`))
	run()
	if len(h.searches) != 3 || h.missing() != 0 {
		t.Errorf("then %v, %d missing", h.searches, h.missing())
	}
}

// What comes after a failure of a title that was confirmed.
func TestImportAfterAFailure(t *testing.T) {
	account := fmt.Errorf("a show: %w", &AccountsUnread{Providers: []string{"one"}, Err: errors.New("down")})
	for _, tc := range []struct {
		why   error
		step  int
		tries int // before this one
		want  importTurn
	}{
		{ErrStale, ImportConfirmed, 0, tryAgain},
		{ErrStale, ImportConfirmed, 8, tryAgain},
		{ErrStale, ImportConfirmed, 9, lookNoMore},
		{ErrStale, ImportConfirmed, 10, letGo},
		{core.ErrNotFound, ImportConfirmed, 9, lookNoMore},
		{core.ErrNotFound, ImportMissing, 9, lookNoMore},
		{core.ErrNotFound, ImportMissing, 10, letGo},
		{errors.New("down"), ImportKept, 8, tryAgain},
		{errors.New("down"), ImportKept, 9, letGo},
		{account, ImportConfirmed, 0, tryAgain},
		{account, ImportConfirmed, 9, tryAgain},
		{account, ImportKept, 9, tryAgain},
	} {
		if got := (importRow{step: tc.step, tries: tc.tries}).after(tc.why); got != tc.want {
			t.Errorf("%v at step %d after %d: %d, want %d", tc.why, tc.step, tc.tries, got, tc.want)
		}
	}
}
