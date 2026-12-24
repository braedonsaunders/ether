package collections

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// listStep is what a list gives at one build; the last one stays.
type listStep struct {
	titles  int
	matched int // ids that are known, without their titles
	partial bool
	whole   bool
}

type steppedKind struct {
	fakeKind
	id     string
	titles []core.Title
	steps  []listStep
	builds atomic.Int64
}

func (k *steppedKind) ID() string                                             { return k.id }
func (*steppedKind) Validate(*ValidationError, string, core.CollectionSource) {}
func (k *steppedKind) Gather(g *Gather) {
	step := k.steps[min(int(k.builds.Add(1)), len(k.steps))-1]
	g.Res.titles, g.Res.matched = slices.Clone(k.titles[:step.titles]), step.matched
	if step.partial {
		g.PartialList("ended early", step.titles, "failed", nil)
	} else if !step.whole {
		g.Incomplete()
	}
}

type partialWorld struct {
	t     *testing.T
	svc   *Service
	kind  *steppedKind
	id    string
	clock atomic.Int64
}

func newPartialWorld(t *testing.T, kind, refresh string, steps ...listStep) *partialWorld {
	t.Helper()
	w := &partialWorld{t: t, kind: &steppedKind{id: kind, steps: steps}}
	w.clock.Store(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).Unix())
	now := func() time.Time { return time.Unix(w.clock.Load(), 0).UTC() }
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(now))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	for i := range int64(4) {
		w.kind.titles = append(w.kind.titles, seedTestShow(t, cat, 201+i, "Show", now().AddDate(0, 0, -5)))
	}
	if w.svc, err = New(db, cat, nil, WithNow(now)); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.RegisterSourceKind(w.kind); err != nil {
		t.Fatal(err)
	}
	made, err := w.svc.CreateSpecDeferred(t.Context(), core.CollectionSpec{Name: "A list", MediaType: MediaShow, Refresh: refresh, Sources: []core.CollectionSource{{Kind: kind}}})
	if err != nil {
		t.Fatal(err)
	}
	w.id = made.ID
	return w
}

func (w *partialWorld) row() *specRow {
	w.t.Helper()
	row, err := w.svc.rowByID(w.t.Context(), w.id)
	if err != nil {
		w.t.Fatal(err)
	}
	return row
}

// run lets minutes pass, with a pass of the scheduler at each, and returns at which
// of them the list was built.
func (w *partialWorld) run(minutes int) (at []int) {
	for m := range minutes {
		if m > 0 {
			w.clock.Add(60)
		}
		before := w.kind.builds.Load()
		w.svc.runDue(w.t.Context(), false, 0)
		if w.kind.builds.Load() != before {
			at = append(at, m)
		}
	}
	return at
}

// A build that is not whole is tried again soon, whatever it lacks, and less and less
// often while nothing more comes of it.
func TestPartialBuildSpacing(t *testing.T) {
	short, broken := listStep{titles: 1}, listStep{titles: 1, partial: true}
	whole := listStep{titles: 3, whole: true}
	spaced := []int{0, 1, 3, 7, 15, 31, 63, 123, 183}
	for _, tc := range []struct {
		name  string
		steps []listStep
		want  []int
	}{
		{"never whole", []listStep{short}, spaced},
		{"never read to its end", []listStep{broken}, spaced},
		{"no title at all", []listStep{{}}, spaced},
		{"whole at the second try", []listStep{short, short, whole}, []int{0, 1, 3}},
		{"more titles each time", []listStep{short, {titles: 2}, {titles: 3}, {titles: 4}, {titles: 4, whole: true}}, []int{0, 1, 2, 3, 4}},
		{"more ids each time", []listStep{{matched: 1}, {matched: 2}, {matched: 3}, whole}, []int{0, 1, 2, 3}},
		{"more, then less, then as many", []listStep{short, {titles: 2}, short, {titles: 2}, short, whole}, []int{0, 1, 2, 4, 8, 16}},
		{"whole at once", []listStep{whole}, []int{0}},
	} {
		w := newPartialWorld(t, "testList", RefreshDaily, tc.steps...)
		if got := w.run(200); !slices.Equal(got, tc.want) {
			t.Errorf("%s: built at the minutes %v, want %v", tc.name, got, tc.want)
		}
		if last := tc.steps[len(tc.steps)-1]; w.row().partialBuild == last.whole {
			t.Errorf("%s: partial %v", tc.name, w.row().partialBuild)
		}
	}
}

// Whoever opens a collection does not start a build more often than the schedule.
func TestPartialBuildReads(t *testing.T) {
	w := newPartialWorld(t, "testList", RefreshDaily, listStep{titles: 1})
	w.run(1)
	for minute := range 4 { // tried at 1 and 3
		for range 5 {
			ms, err := w.svc.membersFor(t.Context(), w.row(), true)
			if err != nil || len(ms.keys) != 1 {
				t.Fatalf("%v, %v", ms, err)
			}
		}
		if n, want := w.kind.builds.Load(), []int64{1, 2, 2, 3}[minute]; n != want {
			t.Errorf("minute %d: %d builds, want %d", minute, n, want)
		}
		w.clock.Add(60)
	}
}

// A rebuild that the owner asks for does not wait. One from the queue goes first once.
func TestPartialBuildAskedFor(t *testing.T) {
	w := newPartialWorld(t, "testList", RefreshDaily, listStep{titles: 1})
	w.run(16) // the next one is at 31
	before := w.kind.builds.Load()
	if errs := w.svc.BulkAction(t.Context(), []string{w.id}, "rebuild"); errs[0] != nil {
		t.Fatal(errs)
	}
	if got := w.run(10); !slices.Equal(got, []int{0}) {
		t.Errorf("queued: built at %v", got)
	}
	if _, err := w.svc.Rebuild(t.Context(), w.id); err == nil {
		t.Error("a build that is not whole replaced another")
	}
	if n := w.kind.builds.Load() - before; n != 2 {
		t.Errorf("%d builds", n)
	}
}

// A list whose items are found by title first and fetched later is on its way too.
func TestResolvedItemsCountAsProgress(t *testing.T) {
	w := newPartialWorld(t, "testList", RefreshDaily, listStep{titles: 1})
	g := &Gather{Ctx: t.Context(), Svc: w.svc, Src: core.CollectionSource{Kind: "traktList"}}
	titles, unresolved, pending := g.resolveExternal([]extRef{{TMDB: 201, Type: "show"}, {TMDB: 202, Type: "show"}, {}})
	if len(titles) != 2 || unresolved != 1 || pending != 0 || g.Res.matched != 6 {
		t.Fatalf("%d titles, %d unresolved, %d pending, %d matched", len(titles), unresolved, pending, g.Res.matched)
	}
}

// A list with titles that have to be looked up is tried at every pass while that comes
// further, also when all it finds is that no provider knows them.
func TestUnknownTitlesCountAsProgress(t *testing.T) {
	for _, known := range []int{250, 100, 0} {
		t.Run(fmt.Sprintf("%d of 250 known", known), func(t *testing.T) {
			f := newLongListFixture(t, 0, 0)
			f.tmdb.films, f.lists.films = known, filmRange(1, 250)
			id := f.create(longListSources["Trakt"])
			for minute, last := 0, 0; ; minute++ {
				f.svc.runDue(t.Context(), false, 0)
				row, err := f.svc.rowByID(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				if row.buildHash != "" && !row.partialBuild {
					break
				}
				progress := f.svc.refreshRetries[row.id].progress
				if progress <= last || minute == 10 {
					t.Fatalf("minute %d: progress %d after %d", minute, progress, last)
				}
				last = progress
				f.now = f.now.Add(time.Minute)
			}
			f.wantStored(id, filmRange(1, known))
		})
	}
}
