package keep

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A show keeps what any of its people wants. Whoever edits, stops or presses
// changes their own wish alone, and what nobody wants any more goes, whichever of
// them it was that took it away.
func TestShowKeepsWhatAnybodyWants(t *testing.T) {
	one, two := []int{1}, []int{2}
	both, all := Policy{Seasons: []int{1, 2}}, Policy{All: true}
	other := actor(2, "sources.manage")
	edit := func(p Principal, want Policy) func(*testing.T, Service, *showWorld) {
		return func(t *testing.T, svc Service, w *showWorld) {
			must(svc.EditShow(t.Context(), p, w.show.ID, w.read().revision, ShowEdit{Policy: &want}))
		}
	}
	stop := func(p Principal) func(*testing.T, Service, *showWorld) {
		return func(t *testing.T, svc Service, w *showWorld) { must(svc.UnkeepShow(t.Context(), p, w.show.TitleKey)) }
	}
	press := func(p Principal) func(*testing.T, Service, *showWorld) {
		return func(t *testing.T, svc Service, w *showWorld) {
			must(svc.KeepShow(t.Context(), p, w.show.TitleKey, nil))
		}
	}
	type step struct {
		name string
		do   func(*testing.T, Service, *showWorld)
		want string // is kept after a pass
	}
	for _, tc := range []struct {
		name  string
		first Policy
		steps []step
	}{
		{"both want a season", both, []step{
			{"the other one wants it too", edit(other, Policy{Seasons: two}), "s1e1 s2e1"},
			{"the first one does not any more", edit(keeper, Policy{Seasons: one}), "s1e1 s2e1"},
			{"neither does the other", edit(other, Policy{Seasons: one}), "s1e1"},
		}},
		{"a stop", both, []step{
			{"the other one wants one season", edit(other, Policy{Seasons: two}), "s1e1 s2e1"},
			{"the first one stops", stop(keeper), "s2e1"},
			{"the other one stops", stop(other), ""},
		}},
		{"a press adds", Policy{Seasons: one}, []step{
			{"the other one presses", press(other), "s1e1 s2e1 s3e1"},
			{"who had one season", edit(keeper, Policy{}), "s1e1 s2e1 s3e1"},
			{"the other one stops", stop(other), ""},
		}},
		{"two narrowings before a pass", all, []step{
			{"both", func(t *testing.T, svc Service, w *showWorld) {
				edit(other, both)(t, svc, w)
				edit(keeper, Policy{Seasons: one})(t, svc, w)
				edit(other, Policy{Seasons: one})(t, svc, w)
			}, "s1e1"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newShowWorld(t, tc.first, 1, 1, 1)
			w.pass(20)
			w.hold(sxe(1, 1))
			if tc.first.All || len(tc.first.Seasons) > 1 {
				w.hold(sxe(2, 1))
			}
			for _, s := range tc.steps {
				s.do(t, wishes(w.s), w)
				w.pass(20)
				w.wants(s.name, s.want)
			}
		})
	}
}

// Any other wish is a change of the show, also if it wants the same after it: who
// edits what they were shown before is told so.
func TestWishRaisesRevision(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 1)
	svc, other := wishes(w.s), actor(2, "sources.manage")
	shown := w.read().revision
	for i, want := range []*Policy{{Seasons: []int{1}}, {Seasons: []int{2}}} {
		if woken, revision, _ := w.changes(func() {
			must(svc.EditShow(t.Context(), other, w.show.ID, w.read().revision, ShowEdit{Policy: want}))
		}); woken != 1 || revision != 1 {
			t.Errorf("%d: %d wakes, revision +%d", i, woken, revision)
		}
	}
	if _, err := svc.EditShow(t.Context(), keeper, w.show.ID, shown, ShowEdit{Policy: &Policy{}}); !errors.Is(err, ErrStale) {
		t.Error(err)
	}
	wantSaid(t, w.s, w.show.TitleKey, "kept owner", "kept owner")
}

// What is new counts for each from when they asked for it. Who keeps every season
// keeps what is to come, whatever they say of it.
func TestWishSince(t *testing.T) {
	const day = 24 * time.Hour
	w := newShowWorld(t, Policy{Future: true}, 1)
	svc, other, since := wishes(w.s), actor(2, "sources.manage"), w.clock.db
	w.clock.db = since.Add(9 * day)
	must(svc.EditShow(t.Context(), other, w.show.ID, w.read().revision, ShowEdit{Policy: &Policy{Future: true}}))
	if sh := w.read(); !sh.policy.Since.Equal(since) || sh.narrowed != nil {
		t.Errorf("for both since %v", sh.policy.Since)
	}
	must(svc.UnkeepShow(t.Context(), keeper, w.show.TitleKey))
	if sh := w.read(); !sh.policy.Since.Equal(since.Add(9*day)) || sh.narrowed == nil {
		t.Errorf("for the one who is left since %v", sh.policy.Since)
	}
	for _, tc := range []struct {
		from, to Policy
		narrows  bool
	}{
		{Policy{All: true, Future: true, Since: since}, Policy{All: true}, false},
		{Policy{All: true, Future: true, Since: since}, Policy{All: true, Future: true, Since: since.Add(day)}, false},
		{Policy{Seasons: []int{1}, Future: true, Since: since}, Policy{All: true}, false},
		{Policy{All: true}, Policy{Future: true, Since: since}, true},
		{Policy{Future: true, Since: since}, Policy{Future: true, Since: since.Add(day)}, true},
		{Policy{Future: true, Since: since}, Policy{Seasons: []int{1}}, true},
	} {
		if got := tc.from.narrows(tc.to); got != tc.narrows {
			t.Errorf("%+v to %+v narrows: %t", tc.from, tc.to, got)
		}
	}
}

// What several people take away before a pass goes in the pass, also what one of
// them had only just asked for.
func TestNarrowedTwice(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1, 2, 3}}, 1, 1, 1)
	w.pass(20)
	w.hold(sxe(1, 1), sxe(2, 1), sxe(3, 1))
	less := string(must(json.Marshal(ShowPolicy{Policy: Policy{Seasons: []int{1, 2}}})))
	w.exec(`UPDATE keep_titles SET monitor=? WHERE id=?`, less, w.show.ID)
	w.exec(`UPDATE keep_reasons SET policy=? WHERE keep_id=?`, less, w.show.ID)
	check(t, w.s.LookAt(t.Context(), w.show.TitleKey))
	w.pass(20)
	w.wants("less, and no person's doing", "s1e1 s2e1 s3e1")
	for _, seasons := range [][]int{{1}, {1, 3}, {1}} {
		must(wishes(w.s).EditShow(t.Context(), keeper, w.show.ID, w.read().revision, ShowEdit{Policy: &Policy{Seasons: seasons}}))
	}
	if sh := w.read(); !slices.Equal(sh.narrowed.Seasons, []int{1, 2, 3}) {
		t.Errorf("narrowed from %+v", sh.narrowed)
	}
	w.pass(20)
	w.wants("taken away", "s1e1")
}

// The sum of the wishes is the same in whatever order they are read.
func TestWishesTogether(t *testing.T) {
	at := testEpoch
	some := []Policy{{Seasons: []int{3, 1}}, {Future: true, Since: at.Add(time.Hour)}, {Future: true, Since: at, Specials: true}, {Seasons: []int{2}}, {}}
	want := Policy{Seasons: []int{1, 2, 3}, Future: true, Since: at, Specials: true}
	for turn := range some {
		by := map[Reason]Policy{}
		sum := Policy{}
		for i := range some {
			p := some[(i+turn)%len(some)]
			by[Reason{Reason: [...]string{ReasonOwner, ReasonRequest}[i%2], Source: fmt.Sprint(i)}] = p
			sum = sum.widened(p)
		}
		if lists := map[Reason]Policy{{ReasonList, "1"}: some[0], {ReasonList, "2"}: some[3]}; !slices.Equal(together(lists).Seasons, []int{1, 2, 3}) {
			t.Errorf("two lists: %+v", together(lists))
		}
		by[Reason{ReasonList, "1"}] = Policy{All: true} // beside people it counts nothing
		if fmt.Sprint(sum) != fmt.Sprint(want) || fmt.Sprint(together(by)) != fmt.Sprint(want) {
			t.Errorf("from %d: %+v, %+v", turn, sum, together(by))
		}
	}
}

// Lists count from when the last person stops. One that goes takes nothing away:
// what is held stays, though the show wants less from then on.
func TestReasonOfNobodyLeavesShow(t *testing.T) {
	w := newShowWorld(t, Policy{Seasons: []int{1}}, 1, 1)
	list := Reason{ReasonList, "7"}
	was := w.read().revision
	must(w.s.keepShow(t.Context(), w.show, ShowPolicy{Policy: Policy{All: true}}, list, nil))
	must(w.s.keepShow(t.Context(), w.show, ShowPolicy{Policy: Policy{Seasons: []int{1}}}, Reason{ReasonList, "8"}, nil))
	if sh := w.read(); sh.policy.All || sh.revision != was {
		t.Errorf("beside a person: %+v", sh)
	}
	if still := must(wishes(w.s).UnkeepShow(t.Context(), keeper, w.show.TitleKey)); !still || !w.read().policy.All {
		t.Errorf("without one: still kept %t, %+v", still, w.read())
	}
	w.pass(20)
	w.hold(sxe(2, 1))
	if _, _, err := w.s.removeReason(t.Context(), w.show.ID, list); err != nil {
		t.Fatal(err)
	}
	if sh := w.read(); sh.policy.All || sh.narrowed != nil {
		t.Errorf("%+v", sh)
	}
	w.pass(20)
	w.wants("held", "s1e1 s2e1")
	if on, err := w.s.wanted(t.Context(), w.find(sxe(2, 1)).ID); err != nil || on {
		t.Errorf("work goes on: %t, %v", on, err)
	}
}
