package playback

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A start that the app drops is kept for a while, so that a second press can
// take it up. The viewer did not wait that long: the report says when the app
// left.
func TestADroppedStartSaysWhenTheAppLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := store.OpenTest(t)
		h := newBubbleHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"}, func(h *harness, o *Options) {
			h.db = db
			o.AbandonedPrepareGrace = 30 * time.Second
			o.Now = time.Now
		})
		e := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
		h.m.deps.Engine = e
		stops := make(chan Event, 4)
		h.m.Subscribe(func(ev Event) {
			if ev.Kind == "stop" {
				stops <- ev
			}
		})
		pressed := time.Now()
		decision, drop := context.WithCancel(context.Background())
		first := make(chan error, 1)
		go func() {
			_, err := h.m.PrepareWithin(decision, 0, owner, movieKey, defaultCaps("tv"), "", false)
			first <- err
		}()
		<-e.openEntered
		time.Sleep(55 * time.Millisecond)
		drop()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(e.openRelease)
		stop := <-stops
		if held := time.Since(pressed); held < 30*time.Second {
			t.Fatalf("the start was given up after %s", held)
		}
		if waited := stop.At.Sub(pressed); waited != 55*time.Millisecond {
			t.Fatalf("the report says the app waited %s, want 55ms", waited)
		}
	})
}
