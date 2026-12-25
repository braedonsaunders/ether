package personalize

import (
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// While somebody waits for a page, a viewer's own suggestions are not made. The shared ones
// are, for all pages need them, and so are those that somebody has come to wait for.
func TestSuggestionsGiveWayToWhoeverWaitsForAPage(t *testing.T) {
	var busy atomic.Bool
	var looked atomic.Int64
	busy.Store(true)
	h := newHarness(t, func(o *Options) {
		o.Users = &fakeUsers{users: []core.User{{ID: 1, Username: "one"}, {ID: 2, Username: "two"}}}
		o.ClientBusy = func() bool { looked.Add(1); return busy.Load() }
	})
	made := func(id int64) bool {
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		return h.e.models[id] != nil
	}
	<-h.e.ensureModel(genericID).done
	if !made(genericID) || looked.Load() != 0 {
		t.Fatalf("the shared suggestions are made %t, and looked %d times for others", made(genericID), looked.Load())
	}
	one := h.e.ensureModel(1)
	for looked.Load() == 0 { // it has begun, and gives way
		select {
		case <-one.done:
			t.Fatal("made while somebody waits")
		default:
		}
	}
	if made(1) {
		t.Error("made while somebody waits")
	}
	// Somebody comes to wait for exactly these.
	h.e.waitForModel(1, one)
	<-one.done
	if !made(1) {
		t.Error("not made for whoever waits for it")
	}
	two := h.e.ensureModel(2)
	busy.Store(false)
	<-two.done
	if !made(2) {
		t.Error("not made after that")
	}
}
