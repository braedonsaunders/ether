package keep

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"
)

// A show's policy is stored in one form, whatever way it is asked for, and
// what is not there reads as the default.
func TestShowPolicyStored(t *testing.T) {
	since := day(10).Local()
	for _, tc := range []struct {
		name string
		p    ShowPolicy
		want string
	}{
		{"a plain press", DefaultShowPolicy(since), `{"seasons":"all","future":true,"since":1768003200000,"feeds":true,"auto":true}`},
		{"seasons, in no order", ShowPolicy{Policy: Policy{Seasons: []int{3, 1, 3, 0, -2}, Since: since}}, `{"seasons":[1,3],"future":false,"feeds":false,"auto":false}`},
		{"all, and one by name", ShowPolicy{Policy: Policy{All: true, Seasons: []int{2}, Specials: true}, Auto: true}, `{"seasons":"all","future":false,"specials":true,"feeds":false,"auto":true}`},
		{"nothing", ShowPolicy{}, `{"seasons":[],"future":false,"feeds":false,"auto":false}`},
	} {
		data := must(json.Marshal(tc.p))
		if string(data) != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, data, tc.want)
		}
		var back ShowPolicy
		check(t, json.Unmarshal(data, &back))
		want := tc.p
		want.Policy = want.clean()
		if len(back.Seasons) == 0 && len(want.Seasons) == 0 {
			back.Seasons, want.Seasons = nil, nil
		}
		if !reflect.DeepEqual(back, want) {
			t.Errorf("%s: read back as %+v, want %+v", tc.name, back, want)
		}
	}
	var old ShowPolicy
	check(t, json.Unmarshal([]byte(`{"seasons":"all","future":true}`), &old))
	if !old.All || !old.Future || !old.Since.IsZero() || !old.Feeds || !old.Auto {
		t.Errorf("without the later fields %+v", old)
	}
	for _, bad := range []string{`{}`, `{"seasons":"some"}`, `{"seasons":3}`, `[]`} {
		if err := json.Unmarshal([]byte(bad), &old); err == nil {
			t.Errorf("%s is a policy: %+v", bad, old)
		}
	}
}

// A press only adds; whether an edit takes something away is asked of both
// policies.
func TestPolicyWidensAndNarrows(t *testing.T) {
	early, late := day(5), day(20)
	all, two := Policy{All: true}, Policy{Seasons: []int{2}}
	future := func(p Policy, since time.Time) Policy { p.Future, p.Since = true, since; return p }
	special := func(p Policy) Policy { p.Specials = true; return p }
	for _, tc := range []struct {
		name    string
		p, q    Policy
		both    Policy
		narrows bool // from p to q
	}{
		{"the same", future(two, early), future(two, early), future(two, early), false},
		{"another season", two, Policy{Seasons: []int{3}}, Policy{Seasons: []int{2, 3}}, true},
		{"one season more", two, Policy{Seasons: []int{2, 3}}, Policy{Seasons: []int{2, 3}}, false},
		{"all instead of one", two, all, all, false},
		{"one instead of all", all, two, all, true},
		{"what is new as well", two, future(two, late), future(two, late), false},
		{"nothing new any more", future(two, late), two, future(two, late), true},
		{"new from later on", future(two, early), future(two, late), future(two, early), true},
		{"new from earlier on", future(two, late), future(two, early), future(two, early), false},
		{"the specials too", all, special(all), special(all), false},
		{"no specials", special(all), all, special(all), true},
	} {
		if got := tc.p.widened(tc.q); !reflect.DeepEqual(got, tc.both.clean()) {
			t.Errorf("%s: together %+v, want %+v", tc.name, got, tc.both)
		}
		if got := tc.p.narrows(tc.q); got != tc.narrows {
			t.Errorf("%s: narrows %t", tc.name, got)
		}
		if tc.p.narrows(tc.p.widened(tc.q)) {
			t.Errorf("%s: a press takes something away", tc.name)
		}
	}
	seasons := []int{3, 1}
	Policy{Seasons: seasons}.widened(two)
	if !slices.Equal(seasons, []int{3, 1}) {
		t.Error("a caller's seasons were changed")
	}
}
