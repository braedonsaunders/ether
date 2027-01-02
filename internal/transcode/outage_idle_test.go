package transcode

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// A converted film whose player could not be heard for a while has its two
// minutes from the end of that time.
func TestAConversionOutlivesAnOutage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		heard       time.Duration // since when players can be heard again, 0: always
		keeps, gone time.Duration
	}{
		{"no outage", 0, 119 * time.Second, 121 * time.Second},
		{"three minutes", 3 * time.Minute, 299 * time.Second, 301 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			var elapsed atomic.Int64
			m := newTestManager(t, newFakeRunner(), config.Transcode{}, withNow(func() time.Time { return start.Add(time.Duration(elapsed.Load())) }),
				WithHeardFrom(func() time.Time {
					if tc.heard == 0 {
						return time.Time{}
					}
					return start.Add(tc.heard)
				}))
			s := startSession(t, m, remuxRequest(t, "film", time.Hour))
			for _, at := range []time.Duration{tc.keeps, tc.gone} {
				elapsed.Store(int64(at))
				m.reapIdle(start.Add(at))
				if _, there := m.Session(s.ID()); there != (at == tc.keeps) {
					t.Fatalf("after %v it is there: %v", at, there)
				}
			}
		})
	}
}
