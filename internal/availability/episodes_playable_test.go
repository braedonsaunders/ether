package availability

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A newly opened episode gate tells the cache, once; movies and repeated
// observations of an already open gate do not.
func TestOpenGateReportsNewlyPlayableEpisodes(t *testing.T) {
	x := setup(t)
	got := make(chan []core.RatingKey, 4)
	x.s.d.EpisodesPlayable = func(_ context.Context, keys []core.RatingKey) { got <- keys }
	gp := x.s.currentGatePolicy()
	ep := core.EpisodeKey(77, 1, 5)
	for _, key := range []core.RatingKey{core.MovieKey(1), ep, ep} {
		if err := x.s.openGate(t.Context(), gp, key, "f", x.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case keys := <-got:
		if len(keys) != 1 || keys[0] != ep {
			t.Fatalf("reported %v, want [%v]", keys, ep)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("newly playable episode was not reported")
	}
	select {
	case keys := <-got:
		t.Fatalf("unexpected second report %v", keys)
	case <-time.After(200 * time.Millisecond):
	}
}
