package match

import (
	"testing"
	"time"
)

// Every list of up to four candidates in every state and in every mix of two
// qualities, against the rule said the long way.
func TestNext(t *testing.T) {
	at := func(i int) time.Time { return executionTime.Add(time.Duration(9-i) * time.Hour) }
	states := []state{canGo, waits, unproven, notNow, spent}
	var walk func(all []choice, left int)
	walk = func(all []choice, left int) {
		take, again := next(all)
		wantTake, wantAgain := -1, time.Time{}
		for _, c := range all {
			if c.state == waits || c.state == notNow {
				wantAgain = sooner(wantAgain, c.until)
			}
		}
		// The candidate that is taken: nothing of a better quality can go, is
		// waited for or can be had without proof, and nothing of its own
		// quality is preferred to it.
		first := map[int]int{}
		for i, c := range all {
			if _, ok := first[c.quality]; !ok {
				first[c.quality] = i
			}
		}
		for i, c := range all {
			ok := c.state == canGo || c.state == unproven
			for k, o := range all {
				better, same := first[o.quality] < first[c.quality], o.quality == c.quality
				switch {
				case better && (o.state == canGo || o.state == waits || o.state == unproven),
					same && k < i && o.state == c.state,
					same && c.state == unproven && (o.state == canGo || o.state == waits):
					ok = false
				}
			}
			if ok {
				if wantTake >= 0 {
					t.Fatalf("the rule names two of %v", all)
				}
				wantTake = i
			}
		}
		if take != wantTake || !again.Equal(wantAgain) {
			t.Fatalf("%v: took %d, again %v; want %d, %v", all, take, again, wantTake, wantAgain)
		}
		if left == 0 {
			return
		}
		for _, s := range states {
			for q := range 2 {
				c := choice{state: s, quality: q}
				if s == waits || s == notNow {
					c.until = at(len(all))
				}
				walk(append(all[:len(all):len(all)], c), left-1)
			}
		}
	}
	walk(nil, 4)
	// Not all that is not taken now has a time.
	if take, again := next([]choice{{state: notNow}, {state: notNow, until: at(1)}}); take != -1 || !again.Equal(at(1)) {
		t.Fatal(take, again)
	}
}
