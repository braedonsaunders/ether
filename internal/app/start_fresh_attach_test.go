package app

import (
	"errors"
	"slices"
	"testing"
)

// A kept title that never comes back waits for good. The library is asked for it again
// when it has changed, when the last question failed, and now and then in any case.
func TestKeptTitlesAreLookedForOnlyInAChangedLibrary(t *testing.T) {
	var library uint64
	turn, asked := 0, []int{}
	attachFreshTitles(func() uint64 { return library }, 700, func() (bool, error) {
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
	if !slices.Equal(asked, []int{0, 700, 1000, 1001, 1500}) {
		t.Fatalf("asked at turns %v", asked)
	}
}
