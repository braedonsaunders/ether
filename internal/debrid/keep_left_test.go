package debrid

import (
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Nobody waits any more for an account after the third reading in a row that
// failed, or read of its newest page. One good one brings it back. What is
// known of its items stays usable meanwhile.
func TestKeepAccountIsLeftOut(t *testing.T) {
	for _, kind := range obsListingKinds {
		for _, page := range []bool{false, true} { // which of the two fails
			if page && kind != config.DebridRealDebrid && kind != config.DebridOffcloud {
				continue // its adds need no page
			}
			name := "the whole list"
			if page {
				name = "the newest page"
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
				readInventories(s, t.Context())
				after := keepReadingLife
				if page {
					after = keepPageLife
				}
				a.with(func() {
					a.broken = func(_ int, w http.ResponseWriter) bool { w.WriteHeader(http.StatusBadGateway); return true }
				})
				a.clock.add(after)
				for reading := 1; reading <= 4; reading++ {
					inv := readInventories(s, t.Context())[0]
					if inv.Err == nil || inv.Left != (reading >= 3) || len(inv.Items[testHash]) != 1 {
						t.Errorf("reading %d: left out %t, items %v: %v", reading, inv.Left, inv.Items, inv.Err)
					}
					a.clock.add(keepPauseMax)
				}
				a.with(func() { a.broken = nil })
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || inv.Left {
					t.Errorf("a good one: left out %t: %v", inv.Left, inv.Err)
				}
			})
		}
	}
}
