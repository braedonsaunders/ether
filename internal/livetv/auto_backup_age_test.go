package livetv

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestBackupOpenAge(t *testing.T) {
	for _, mode := range []string{"own", "automatic", "history only", "recovered", "donor"} {
		t.Run(mode, func(t *testing.T) {
			db, err := store.OpenMemory(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var hours atomic.Int64
			now := func() time.Time { return time.Unix(2000000000, 0).Add(time.Duration(hours.Load()) * time.Hour) }
			clock := func(o *Options) { o.Now = now }
			s := historyService(t, db, clock)
			defer func() { s.Close() }()
			primary := StreamSource{ID: "primary", URL: "http://one.invalid/live", Enabled: true}
			a := StreamSource{ID: "a", URL: "http://a.invalid/live", Enabled: true, AutoFrom: "aa", Priority: 1}
			b := StreamSource{ID: "b", URL: "http://b.invalid/live", Enabled: true, AutoFrom: "bb", Priority: 2}
			c := Channel{ID: "channel", Kind: "iptv", Enabled: true, StreamSources: []StreamSource{primary, a, b}}
			target, src := c.ID, a
			if mode == "own" {
				src = primary
			}
			if mode == "donor" {
				target = a.AutoFrom
				src.ID = stableID(target, "playlist")
			}
			fail := func() {
				if mode == "history only" || mode == "recovered" || mode == "donor" {
					s.noteSourceOpen(target, src, providerResponseError(502), false, time.Time{})
					if mode == "recovered" {
						s.noteSourceOpen(target, src, nil, true, time.Time{})
					}
				} else {
					s.recordSourceHealth(target, src, providerResponseError(502), false)
				}
			}
			check := func(held bool) {
				t.Helper()
				got := s.orderedSourceCandidates(c)
				idx := 1
				want := a.ID
				if mode == "own" {
					idx = 0
					want = primary.ID
				}
				if held {
					want = b.ID
					if mode == "own" {
						want = a.ID
					}
				}
				if len(got) != 3 || got[idx].ID != want {
					t.Errorf("%d hours: wanted %s in place %d, got %+v", hours.Load(), want, idx, got)
				}
			}
			fail()
			hours.Store(1)
			check(true)
			hours.Store(23)
			s.noteSourceMode(target, src, "copy", "stopped")
			hours.Store(25)
			check(false)
			s.Close()
			s = historyService(t, db, clock)
			check(false)
			fail()
			check(true)
		})
	}
}
