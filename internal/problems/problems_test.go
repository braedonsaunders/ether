package problems

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestStore(t *testing.T) (*Store, *sql.DB, *clock) {
	t.Helper()
	db := store.OpenTest(t)
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	return NewStore(db, c.now), db, c
}

func limitSignal(c *clock, indexer string) Signal {
	sig := indexerLimitSignal(indexer, `indexer "`+indexer+`" hits budget: indexer daily budget exhausted`)
	sig.At = c.now()
	return sig
}

func applySignals(t *testing.T, s *Store, sigs ...Signal) []change {
	t.Helper()
	byKey := map[string]*batch{}
	var order []string
	for _, sig := range sigs {
		key := sig.Key()
		if byKey[key] == nil {
			byKey[key] = &batch{key: key}
			order = append(order, key)
		}
		byKey[key].signals = append(byKey[key].signals, sig)
	}
	var batches []batch
	for _, key := range order {
		batches = append(batches, *byKey[key])
	}
	changes, err := s.apply(context.Background(), batches)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	return changes
}

func TestRepeatsFoldIntoOneSituation(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	first := applySignals(t, s, limitSignal(c, "NZBGeek"))
	if len(first) != 1 || !first[0].opened {
		t.Fatalf("first write = %+v, want one opened situation", first)
	}
	c.add(time.Minute)
	var burst []Signal
	for range 6 {
		burst = append(burst, limitSignal(c, "nzbgeek "))
	}
	second := applySignals(t, s, burst...)
	if len(second) != 1 || second[0].opened || second[0].reopened {
		t.Fatalf("repeat write = %+v, want the same situation", second)
	}
	sit := second[0].situation
	if sit.ID != first[0].situation.ID || sit.Count != 7 {
		t.Fatalf("situation = %+v, want id %d with 7 occurrences", sit, first[0].situation.ID)
	}
	if !sit.LastSeen.Equal(c.now()) || !sit.FirstSeen.Equal(c.now().Add(-time.Minute)) {
		t.Fatalf("seen = %v..%v", sit.FirstSeen, sit.LastSeen)
	}
	occ, err := s.Occurrences(ctx, sit.ID)
	if err != nil {
		t.Fatal(err)
	}
	// One row for the first write, then three rows and a folded row for the
	// burst of six.
	if len(occ) != 5 || occ[4].Repeats != 3 {
		t.Fatalf("occurrences = %d (last repeats %d), want 5 with the last folding 3", len(occ), occ[len(occ)-1].Repeats)
	}
	list, err := s.List(ctx, Query{Status: StatusOpen})
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].Ref != RefOf(sit.ID) || len(list[0].Affected.Sources) != 1 || !strings.EqualFold(list[0].Affected.Sources[0], "NZBGeek") {
		t.Fatalf("listed = %+v", list[0])
	}
}

func TestRefs(t *testing.T) {
	for in, want := range map[string]int64{"P-12": 12, "p12": 12, "12": 12, " P-3 ": 3} {
		if got, ok := ParseRef(in); !ok || got != want {
			t.Fatalf("ParseRef(%q) = %d, %v", in, got, ok)
		}
	}
	for _, bad := range []string{"", "P-", "P-0", "Q-1", "P-x"} {
		if _, ok := ParseRef(bad); ok {
			t.Fatalf("ParseRef(%q) accepted", bad)
		}
	}
	if RefOf(7) != "P-7" {
		t.Fatal(RefOf(7))
	}
}

func TestResolvedSituationReopens(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	sit := applySignals(t, s, limitSignal(c, "NZBGeek"))[0].situation
	if _, err := s.SetStatus(ctx, sit.ID, StatusResolved); err != nil {
		t.Fatal(err)
	}
	if counts, _ := s.Counts(ctx); counts.Open != 0 {
		t.Fatalf("open after resolve = %d", counts.Open)
	}
	c.add(time.Hour)
	got := applySignals(t, s, limitSignal(c, "NZBGeek"))[0]
	if !got.reopened || got.opened || got.situation.ID != sit.ID {
		t.Fatalf("change = %+v, want the same situation reopened", got)
	}
	if got.situation.Status != StatusOpen || got.situation.Recurrences != 1 || got.situation.Count != 2 {
		t.Fatalf("reopened = %+v", got.situation)
	}
	occ, _ := s.Occurrences(ctx, sit.ID)
	var kinds []string
	for _, o := range occ {
		kinds = append(kinds, o.Kind)
	}
	if strings.Join(kinds, ",") != "occurrence,resolved,reopened,occurrence" {
		t.Fatalf("timeline kinds = %v", kinds)
	}
}

func TestMutedSituationCountsButStaysMuted(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	sit := applySignals(t, s, limitSignal(c, "NZBGeek"))[0].situation
	if _, err := s.SetStatus(ctx, sit.ID, StatusMuted); err != nil {
		t.Fatal(err)
	}
	got := applySignals(t, s, limitSignal(c, "NZBGeek"))[0]
	if got.reopened || got.opened || got.situation.Status != StatusMuted || got.situation.Count != 2 {
		t.Fatalf("muted change = %+v", got)
	}
	counts, _ := s.Counts(ctx)
	if counts.Open != 0 || counts.Muted != 1 {
		t.Fatalf("counts = %+v", counts)
	}
	reopened, err := s.SetStatus(ctx, sit.ID, StatusOpen)
	if err != nil || reopened.Status != StatusOpen {
		t.Fatalf("unmute = %+v, %v", reopened, err)
	}
	if _, err := s.SetStatus(ctx, sit.ID, "gone"); err != ErrInvalidStatus {
		t.Fatalf("bad status err = %v", err)
	}
	if _, err := s.SetStatus(ctx, 999, StatusResolved); err != ErrNotFound {
		t.Fatalf("missing err = %v", err)
	}
}

func TestPlaybackSeverityRisesWithViewers(t *testing.T) {
	s, _, c := newTestStore(t)
	var sigs []Signal
	for _, viewer := range []string{"Ana", "Ben", "Cy"} {
		sigs = append(sigs, Signal{At: c.now(), Category: CategoryPlayback, Cause: CausePlayFailed, Subject: "42", Title: "Dune failed to start", Severity: SeverityWarning, Viewer: viewer})
	}
	sit := applySignals(t, s, sigs...)[0].situation
	if sit.Severity != SeverityError || len(sit.Affected.Viewers) != 3 || sit.Affected.Viewers[0] != "Cy" {
		t.Fatalf("situation = %+v", sit)
	}
}

func TestOccurrencesAreCapped(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	var id int64
	for range MaxOccurrences + 20 {
		c.add(time.Second)
		id = applySignals(t, s, limitSignal(c, "NZBGeek"))[0].situation.ID
	}
	occ, _ := s.Occurrences(ctx, id)
	if len(occ) != MaxOccurrences {
		t.Fatalf("occurrences kept = %d, want %d", len(occ), MaxOccurrences)
	}
	sit, _ := s.Get(ctx, id)
	if sit.Count != MaxOccurrences+20 {
		t.Fatalf("count = %d", sit.Count)
	}
}

func TestPruneDropsOldResolvedSituations(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	old := applySignals(t, s, limitSignal(c, "Old"))[0].situation
	stillOpen := applySignals(t, s, limitSignal(c, "Open"))[0].situation
	if _, err := s.SetStatus(ctx, old.ID, StatusResolved); err != nil {
		t.Fatal(err)
	}
	c.add(Retention + time.Hour)
	fresh := applySignals(t, s, limitSignal(c, "Fresh"))[0].situation
	if _, err := s.SetStatus(ctx, fresh.ID, StatusResolved); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, old.ID); err != ErrNotFound {
		t.Fatalf("old resolved situation kept: %v", err)
	}
	if _, err := s.Get(ctx, stillOpen.ID); err != nil {
		t.Fatalf("open situation pruned: %v", err)
	}
	if _, err := s.Get(ctx, fresh.ID); err != nil {
		t.Fatalf("recent resolved situation pruned: %v", err)
	}
	if occ, _ := s.Occurrences(ctx, stillOpen.ID); len(occ) != 0 {
		t.Fatalf("old occurrences of an open situation kept: %d", len(occ))
	}
}

func TestListFilters(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	applySignals(t, s, limitSignal(c, "NZBGeek"))
	crash := Signal{At: c.now(), Category: CategoryServer, Cause: CauseCrash, Title: "Ether crashed and restarted", Severity: SeverityCritical, Error: "exit status 2"}
	crashed := applySignals(t, s, crash)[0].situation
	cases := []struct {
		name string
		q    Query
		want int
	}{
		{"all", Query{}, 2},
		{"category", Query{Category: CategoryServer}, 1},
		{"severity", Query{Severity: SeverityError}, 1},
		{"search", Query{Q: "nzbgeek"}, 1},
		{"search error", Query{Q: "exit status"}, 1},
		{"ref", Query{Q: crashed.Ref}, 1},
		{"since", Query{Since: c.now().Add(time.Minute)}, 0},
		{"like escapes", Query{Q: "%"}, 0},
	}
	for _, tc := range cases {
		got, err := s.List(ctx, tc.q)
		if err != nil || len(got) != tc.want {
			t.Fatalf("%s: got %d (%v), want %d", tc.name, len(got), err, tc.want)
		}
	}
	counts, _ := s.Counts(ctx)
	if counts.Open != 2 || counts.Critical != 1 || counts.Warning != 1 {
		t.Fatalf("counts = %+v", counts)
	}
}

func TestRelatedSharesReleaseOrTitle(t *testing.T) {
	s, _, c := newTestStore(t)
	ctx := context.Background()
	report := ReportSignal(c.now(), 7, "Ana", "rel-1", "Dune.2021.2160p", "Dune", 42, "Wrong language", "")
	play := Signal{At: c.now(), Category: CategoryPlayback, Cause: CausePlayFailed, Subject: "42", Title: "Dune failed to start", Severity: SeverityWarning, RatingKey: 42, ReleaseID: "rel-1"}
	other := Signal{At: c.now(), Category: CategoryPlayback, Cause: CausePlayFailed, Subject: "43", Title: "Arrival failed to start", RatingKey: 43}
	changes := applySignals(t, s, report, play, other)
	related, err := s.Related(ctx, changes[0].situation.ID)
	if err != nil || len(related) != 1 || related[0].ID != changes[1].situation.ID {
		t.Fatalf("related = %+v, %v", related, err)
	}
}
