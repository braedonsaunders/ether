package keep

import (
	"fmt"
	"testing"
)

// An outage seen in only one reading must not turn into losses. The first
// reading lists none of the 40 copies. Six hours later the provider is
// coming back and still leaves out a few, too few to look like an outage.
// The missing ones have been seen missing once in a reading that can be
// trusted, not twice.
func TestObservationOutageThenPartialRecovery(t *testing.T) {
	const total = 40
	for _, tc := range []struct {
		name    string
		missing []int // of each reading in turn
		gone    int
	}{
		{"outage, then 9 missing", []int{total, 9}, 0},
		{"outage twice, then 9 missing", []int{total, total, 9}, 0},
		{"outage, then 9 missing for good", []int{total, 9, 9, 9}, 9},
		{"9 missing twice", []int{9, 9}, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, _, clock := newTestStore(t)
			var holds []Hold
			for i := 1; i <= total; i++ {
				_, h := trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
				holds = append(holds, h)
			}
			for _, missing := range tc.missing {
				clock.db = clock.db.Add(accountInterval)
				l := observed(nil)
				for i, h := range holds[missing:] {
					l.Items[fmt.Sprint(missing+i+1)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
				}
				check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), l))
			}
			gone := 0
			for _, h := range holds {
				if must(s.AllRoutes(ctx, h.ID))[0].Status == RouteGone {
					gone++
				}
			}
			if gone != tc.gone {
				t.Errorf("%d copies are gone, want %d", gone, tc.gone)
			}
		})
	}
}
