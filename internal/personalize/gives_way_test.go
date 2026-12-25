package personalize

import (
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// While somebody waits for a page, suggestions that nobody waits for are not made, and hold
// neither a worker nor a lock: whoever is waited for comes at once. The first shared ones are
// made, for all pages need them; what they lack yet comes later.
func TestSuggestionsStandBackWhileSomebodyWaitsForAPage(t *testing.T) {
	var busy atomic.Bool
	var looked atomic.Int64
	busy.Store(true)
	h := newHarness(t, func(o *Options) {
		o.ClientBusy = func() bool { looked.Add(1); return busy.Load() }
		for id := range int64(5) {
			o.Users = &fakeUsers{users: append(usersOf(o.Users), core.User{ID: id + 1, Username: string(rune('a' + id))})}
		}
	})
	state := func(id int64) (made, first, started, stood bool) {
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		m, f := h.e.models[id], h.e.flights[id]
		return m != nil, m != nil && m.first, f != nil && f.started, f != nil && f.stoodBack
	}
	until := func(f *flight, reached func() bool) {
		t.Helper()
		for !reached() {
			select {
			case <-f.done:
				if !reached() {
					t.Fatal("made to the end while somebody waits")
				}
			default:
				runtime.Gosched()
			}
		}
	}
	shared := h.e.ensureModel(genericID)
	until(shared, func() bool { made, _, _, _ := state(genericID); return made })
	if _, first, _, _ := state(genericID); !first {
		t.Error("the shared suggestions of the page are not the first ones")
	}
	// More viewers come than there are workers. None of them is made, and none holds one.
	var others []*flight
	for id := range int64(4) {
		f := h.e.ensureModel(id + 1)
		others = append(others, f)
		until(f, func() bool { _, _, _, stood := state(id + 1); return stood })
		if made, _, started, _ := state(id + 1); made || started {
			t.Fatalf("viewer %d: made %t, begun %t", id+1, made, started)
		}
	}
	// Somebody waits for theirs.
	theirs := h.e.ensureModel(5)
	h.e.waitForModel(5, theirs)
	<-theirs.done
	if made, _, _, _ := state(5); !made {
		t.Error("not made for whoever waits for them")
	}
	for id := range int64(4) {
		if made, _, _, _ := state(id + 1); made {
			t.Errorf("viewer %d: made while somebody waits", id+1)
		}
	}
	busy.Store(false)
	<-shared.done
	for id, f := range others {
		<-f.done
		if made, _, _, _ := state(int64(id + 1)); !made {
			t.Errorf("viewer %d: not made after that", id+1)
		}
	}
	if _, first, _, _ := state(genericID); first {
		t.Error("the shared suggestions stay the first ones")
	}
}

func usersOf(source any) []core.User {
	if f, ok := source.(*fakeUsers); ok {
		return f.users
	}
	return nil
}

// Whoever makes their suggestions anew waits for a build queued just before. That request is
// itself one somebody waits for: the build must not stand back for it.
func TestAQueuedBuildDoesNotStandBackForWhoeverWaitsForIt(t *testing.T) {
	var busy atomic.Bool
	h := newHarness(t, func(o *Options) { o.ClientBusy = busy.Load })
	user := core.User{ID: 1, IsOwner: true}
	h.rebuild(user)
	busy.Store(true)
	f := h.e.queueModel(user.ID, false, false, true, h.clock.Now())
	for stood := false; !stood; runtime.Gosched() {
		h.e.mu.Lock()
		stood = f.stoodBack
		h.e.mu.Unlock()
	}
	if err := h.e.waitForQueued(t.Context(), user.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.done:
	default:
		t.Error("not waited for")
	}
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if !f.waited {
		t.Error("the build stood back until its limit")
	}
}
