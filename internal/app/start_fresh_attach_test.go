package app

import (
	"errors"
	"testing"
)

// A kept title that never comes back waits for good. The library is asked for it again
// only when it has changed, or when the last question failed.
func TestKeptTitlesAreLookedForOnlyInAChangedLibrary(t *testing.T) {
	var library uint64
	turn, asked := 0, []int{}
	attachFreshTitles(func() uint64 { return library }, func() (bool, error) {
		asked = append(asked, turn)
		if turn == 1000 {
			return true, errors.New("busy")
		}
		return turn < 1500, nil
	}, func() bool {
		turn++
		if turn == 1000 || turn == 1500 {
			library++
		}
		return turn < 2000
	})
	if len(asked) != 4 || asked[0] != 0 || asked[1] != 1000 || asked[2] != 1001 || asked[3] != 1500 {
		t.Fatalf("asked at turns %v", asked)
	}
}
