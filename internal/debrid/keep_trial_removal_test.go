package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A cached-only add leaves, and selects files, only when the same request
// would remove the item again: "remove uncached" is read once for both.
// Turned on after the request was built it allows nothing, turned off it
// stops what has not left yet.
func TestTrialReadsRemovalOnce(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after bool
		listed        bool // it changes at the account's listing, before the add; else at the add
		sent, removed bool
	}{
		{"on", true, true, false, true, true},
		{"off", false, false, false, false, false},
		{"turned on before the add", false, true, true, false, false},
		{"turned off before the add", true, false, true, false, false},
		{"turned off after the add", true, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			a := newRDSelect(t, false, false, "/Film.mkv")
			a.after = "downloading"
			s := keepAll(a.f.service(store.OpenTest(t), nil))
			set := func(on bool) {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.cfg.RemoveUncached = on
			}
			set(tc.before)
			listed := false
			change := func() { listed = true; set(tc.after) }
			if tc.listed {
				a.onList = change
			} else {
				a.onAdd = change
			}
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			flushClaims(t, s.claims)
			s.Close()
			if tc.listed && listed != tc.before { // an add that may not leave reads nothing
				t.Fatalf("listed %t", listed)
			}
			if (a.f.adds.Load() == 1) != tc.sent || (len(a.selects()) == 1) != tc.removed || (a.f.removes.Load() == 1) != tc.removed || KeepTrialStays(err) == tc.removed {
				t.Fatalf("%d adds, selections %v, %d removed, receipt %+v, %v", a.f.adds.Load(), a.selects(), a.f.removes.Load(), r, err)
			}
		})
	}
}
