package localmedia

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The look at all folders after a start begins at once. Between two folders it stands back
// for people, but for some minutes in all at most, however many folders there are, and not
// while somebody waits for one of these folders.
func TestCatchUpStandsBackBetweenFolders(t *testing.T) {
	db := store.OpenTest(t)
	waits := false
	defer store.CountPeople(db, func() bool { return waits })()
	for name, tc := range map[string]struct {
		waits, urgent bool
		want          time.Duration
	}{
		"nobody waits":                     {false, false, 0},
		"somebody always waits":            {true, false, catchUpStandsBack},
		"somebody waits for these folders": {true, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				waits = tc.waits
				began, catchUp := time.Now(), &catchUpScan{left: catchUpStandsBack}
				for range 1000 {
					catchUp.standBack(t.Context(), db, func() bool { return tc.urgent })
				}
				if took := time.Since(began); took < tc.want || took > tc.want+time.Second {
					t.Errorf("a thousand folders stood back for %s, want %s", took, tc.want)
				}
			})
		})
	}
}
