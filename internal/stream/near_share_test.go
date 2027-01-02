package stream

import (
	"slices"
	"testing"
)

func TestShareAmongViewers(t *testing.T) {
	a, b, d := &sessionTally{}, &sessionTally{}, &sessionTally{}
	type reader struct {
		name    string
		session *sessionTally
		ahead   int64
	}
	for _, tc := range []struct {
		name    string
		readers []reader // in order of their last read
		want    []string
	}{
		{"nobody", nil, nil},
		{"one viewer", []reader{{"a", a, 5}}, []string{"a"}},
		{"one viewer after a seek", []reader{{"new", a, 9}, {"old", a, 2}}, []string{"new", "old"}},
		{"the one with less first", []reader{{"a", a, 9}, {"b", b, 2}}, []string{"b", "a"}},
		{"as much each: who read last", []reader{{"a", a, 4}, {"b", b, 4}}, []string{"a", "b"}},
		{"one has read past what was ordered", []reader{{"a", a, 0}, {"b", b, -3}}, []string{"a", "b"}},
		{
			"a position a viewer left comes after everybody",
			[]reader{{"a", a, 9}, {"left by a", a, 0}, {"b", b, 2}, {"d", d, 4}, {"left by b", b, 0}},
			[]string{"b", "d", "a", "left by a", "left by b"},
		},
		{"a read of no session", []reader{{"a", a, 9}, {"none", nil, 1}}, []string{"none", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := map[*cursor]string{}
			var cursors []*cursor
			for _, r := range tc.readers {
				c := &cursor{next: 100, frontier: 100 + r.ahead}
				c.tally.Store(r.session)
				names[c] = r.name
				cursors = append(cursors, c)
			}
			shareAmongViewers(cursors)
			var got []string
			for _, c := range cursors {
				got = append(got, names[c])
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
