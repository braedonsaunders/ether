package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A film that was watched to its end isn't read once more for anything.
func TestAWatchedFilmIsNotReadAgain(t *testing.T) {
	a := mkv("A", 200_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{a}, []string{"A"})
	ps := h.prepare(owner, movieKey, "c1")
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay, AudioStream: 1})
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady
	src, ok := g.src.(*fakeSource)
	if !ok {
		t.Fatalf("the harness plays a %T", g.src)
	}
	h.m.PlaybackSessionProgress(ps.ID, 10*time.Second, "playing")
	reads := src.reads.Load()
	h.m.PlaybackSessionProgress(ps.ID, 99*time.Second, "playing")
	h.m.PlaybackSessionProgress(ps.ID, 99*time.Second, "stopped")
	if err := h.m.Close(); err != nil { // everything that runs behind a play has ended
		t.Fatal(err)
	}
	if n := src.reads.Load() - reads; n != 0 {
		t.Errorf("%d reads after the film was watched", n)
	}
}
