package livetv

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The guides of an owner's own channels are made together after a start. Home is told once
// that they are ready, not after each of them, and one that takes long does not keep the
// others from it for more than a second.
func TestHomeIsToldOnceOfSeveralGuides(t *testing.T) {
	for name, tc := range map[string]struct {
		ready []time.Duration // when each of the guides is
		told  []time.Duration // when Home is
	}{
		"together":                {[]time.Duration{100, 200, 300, 400}, []time.Duration{400}},
		"one alone":               {[]time.Duration{300}, []time.Duration{300}},
		"one takes long":          {[]time.Duration{100, 200, 300, 60000}, []time.Duration{1100, 60000}},
		"one after another":       {[]time.Duration{100, 1000, 1900, 2500}, []time.Duration{1100, 2500}},
		"the last at the moment":  {[]time.Duration{100, 1050}, []time.Duration{1050}},
		"one failed, one is long": {[]time.Duration{-50, 100, 5000}, []time.Duration{1100, 5000}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &Service{}
				s.virtualGuide.inflight = map[string]*virtualGuideFlight{"a strip": {done: make(chan struct{})}} // no guide
				start, epoch := time.Now(), core.HomeWorkEpoch()
				for i, at := range tc.ready {
					id := fmt.Sprint(i)
					f := &virtualGuideFlight{done: make(chan struct{}), wanted: make(chan struct{})}
					s.virtualGuide.mu.Lock() // the timer of an earlier one reads it
					s.virtualGuide.inflight[id] = f
					s.virtualGuide.mu.Unlock()
					failed := at < 0
					time.AfterFunc(max(at, -at)*time.Millisecond, func() {
						if !failed {
							s.noteGuideWarmed(id)
						}
						time.Sleep(50 * time.Millisecond) // its search index
						s.guideFlightDone(id, f)
					})
				}
				var told []time.Duration
				for range 7000 {
					time.Sleep(10 * time.Millisecond)
					synctest.Wait()
					for now := core.HomeWorkEpoch(); epoch < now; epoch++ {
						told = append(told, time.Since(start)/time.Millisecond)
					}
				}
				if fmt.Sprint(told) != fmt.Sprint(tc.told) {
					t.Errorf("Home was told at %v, want %v", told, tc.told)
				}
			})
		})
	}
}

// A Home begun between two guides lacks the second. It is told of it, and a guide that nobody
// makes others beside, such as the plan of a personal channel, is told at once.
func TestHomeBegunBetweenTwoGuidesIsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Service{}
		s.virtualGuide.inflight = map[string]*virtualGuideFlight{"slow": {done: make(chan struct{}), wanted: make(chan struct{})}}
		s.noteGuideWarmed("one")
		time.Sleep(guideBellAfter / 2)
		begun := core.HomeWorkEpoch()
		s.noteGuideWarmed("two")
		time.Sleep(guideBellAfter)
		synctest.Wait()
		if core.HomeWorkEpoch() != begun+1 {
			t.Errorf("it is told %d times that the second guide is ready", core.HomeWorkEpoch()-begun)
		}
		s.guideFlightDone("slow", s.virtualGuide.inflight["slow"])
		if core.HomeWorkEpoch() != begun+1 {
			t.Error("it is told again although nothing is new")
		}
		s.noteGuideWarmed("")
		if core.HomeWorkEpoch() != begun+2 {
			t.Error("it isn't told at once of a guide that is the only one")
		}
	})
}
