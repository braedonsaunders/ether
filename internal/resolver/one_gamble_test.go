package resolver

import (
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A copy found right by opening it lets one better copy go first and is next.
func TestOneGamble(t *testing.T) {
	// A copy at a place in the profile's quality order.
	of := func(id string, heard audioHeard, position int) candidate {
		return candidate{rel: core.Release{ID: id, Info: core.ReleaseInfo{Height: []int{720, 1080, 2160}[position]}},
			heard: heard, langOK: true, fallback: position == 0, keys: rankKeys{position: position}}
	}
	opened := of("opened", heardOpened, 1)
	named := of("named", heardNamed, 1)
	belowNamed := of("low", heardNamed, 0)
	best, second := of("best", heardUnknown, 2), of("second", heardUnknown, 2)
	same := of("same", heardUnknown, 1)
	lacking := of("lacking", heardLacking, 2)
	local := opened
	local.localFirst = true

	for _, tc := range []struct {
		name           string
		cands          []candidate
		again, resumed bool
		height         int
		aside          string
		want           string
	}{
		{name: "a better copy is tried once", cands: []candidate{opened, best, second}, want: "best opened second"},
		{name: "a retry takes the copy found right", cands: []candidate{best, opened, second}, again: true, want: "opened best second"},
		{name: "a title half watched is left as sorted", cands: []candidate{opened, best}, resumed: true, want: "opened best"},
		{name: "a stated language keeps its place", cands: []candidate{named, best}, want: "named best"},
		{name: "a poorer copy with a stated language does not", cands: []candidate{best, second, belowNamed}, want: "best low second"},
		{name: "one quality is reused at once", cands: []candidate{opened, same}, want: "opened same"},
		{name: "and goes ahead of an unchecked copy of it", cands: []candidate{same, opened}, want: "opened same"},
		{name: "copies found lacking follow it", cands: []candidate{lacking, opened}, want: "opened lacking"},
		{name: "a copy set aside is not tried", cands: []candidate{opened, best, second}, aside: "best", want: "second opened best"},
		{name: "nothing above what the device asked for", cands: []candidate{opened, best}, height: 1080, want: "opened best"},
		{name: "the owner's own file is not gambled against", cands: []candidate{local, best}, want: "opened best"},
		{name: "nothing known right", cands: []candidate{best, lacking}, want: "best lacking"},
	} {
		setAside := func(c candidate) bool { return c.rel.ID == tc.aside }
		got := slices.Clone(tc.cands)
		// The walk applies it again to what an earlier step arranged.
		for range 2 {
			got = oneGamble(got, tc.again, tc.resumed, tc.height, setAside, nil)
			var ids []string
			for _, c := range got {
				ids = append(ids, c.rel.ID)
			}
			if order := strings.Join(ids, " "); order != tc.want {
				t.Errorf("%s: %s, want %s", tc.name, order, tc.want)
			}
		}
	}
}
