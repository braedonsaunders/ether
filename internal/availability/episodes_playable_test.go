package availability

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A newly opened episode gate tells the cache, once, before openGate
// returns; movies and repeated observations of an open gate do not.
func TestOpenGateReportsNewlyPlayableEpisodes(t *testing.T) {
	x := setup(t)
	var got [][]core.RatingKey
	x.s.d.EpisodesPlayable = func(keys []core.RatingKey) { got = append(got, keys) }
	gp := x.s.currentGatePolicy()
	ep := core.EpisodeKey(77, 1, 5)
	for _, key := range []core.RatingKey{core.MovieKey(1), ep, ep} {
		if err := x.s.openGate(t.Context(), gp, key, "f", x.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != ep {
		t.Fatalf("reported %v, want one report of [%v]", got, ep)
	}
}
