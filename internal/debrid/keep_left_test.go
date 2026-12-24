package debrid

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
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

// An open add uses the reading made for it for six hours. Then, and as long as
// none got to the end of the list, it has the account read again.
func TestLastKeepReading(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
			observe := func() {
				a.clock.add(time.Second)
				s.ObserveKeepAccount(core.WithKeptBackground(t.Context()), "account", func(context.Context) (time.Time, error) { return s.now(), nil })
			}
			last := func(add string, want bool) {
				t.Helper()
				a.clock.add(time.Second)
				if o, ok := s.LastKeepReading("account", add); ok != want || ok && len(o.Rows) != 1 {
					t.Errorf("%s: %t, %+v", add, ok, o.Rows)
				}
			}
			observe()
			last("A", false) // it was not made for this add
			a.with(func() {
				a.broken = func(_ int, w http.ResponseWriter) bool { w.WriteHeader(http.StatusBadGateway); return true }
			})
			for range keepLeftAfter + 1 {
				observe()
				last("A", false)
			}
			a.with(func() { a.broken = nil })
			observe()
			last("A", true)
			last("B", false)
			a.clock.add(keepReadingLife)
			last("A", false)
		})
	}
}
