package livetv

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// Run unchanged with the beta.1 tap. A successful sniff can also mean
// it read the old reserve, so compare the first packet as well.
func TestTenSecondReturnWithinProbeBudget(t *testing.T) {
	for _, budget := range []time.Duration{steadyProbeBudget, iptvProbeBudget} {
		synctest.Test(t, func(t *testing.T) {
			var s Service
			ss := &session{}
			const raw = "http://provider/input"
			g := &inputGrant{ctx: t.Context(), resources: map[string]*relayResource{"0": {url: raw}}}
			s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
			r := &s.inputRelay.taps
			old := &inputGrant{ctx: t.Context()}
			tap, _, _ := r.acquire(g.rootTapKey(raw, nil, nil), "", 0, old)
			defer r.release(old)
			defer r.release(g)
			tap.failed = true
			tap.ts = newTSSplicer()
			tap.status = 200
			tap.ring = make([]byte, 8*tsPacket)
			tap.writeLocked(makeValidTSPacket())
			close(tap.ready)
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), budget)
			defer cancel()
			time.AfterFunc(10*time.Second, func() {
				tap.mu.Lock()
				tap.failed = false
				pkt := makeValidTSPacket()
				pkt[3] = 42
				tap.writeLocked(pkt)
				tap.mu.Unlock()
			})
			prefix, _, err := s.sniffInput(ctx, ss, 7)
			t.Logf("budget %s, after %s, prefix %x, err %v", budget, time.Since(start), prefix, err)
			if time.Since(start) > budget || len(prefix) > 3 && prefix[3] == 42 {
				t.Fatal("unexpected fresh data before return")
			}
			time.Sleep(10 * time.Second)
		})
	}
}
