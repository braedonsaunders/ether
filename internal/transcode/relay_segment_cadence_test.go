package transcode

import (
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRelaySegmentCadence(t *testing.T) {
	for _, seconds := range []time.Duration{2, 4, 6, 10} {
		piece := seconds * time.Second
		for _, cadence := range []time.Duration{piece, piece * 2} {
			for spacing := 1900 * time.Millisecond; spacing <= 2300*time.Millisecond; spacing += 100 * time.Millisecond {
				f := newEncodeSpeedFixture(core.ProtocolHLS)
				s, r := f.s, f.r
				s.log = slog.New(slog.DiscardHandler)
				s.liveInput, s.ownedRelay, r.spec.LiveInput = true, true, true
				s.headerRecovering = true
				s.container = ContainerFMP4
				r.spec.Info.Container = "hls"
				r.produced, r.maxDone = 10, 9
				r.requested = r.started
				s.firstSentLogged = true
				s.liveInputGiven = func(from time.Time) (time.Duration, time.Time) {
					var first time.Time
					var media time.Duration
					for n := range 32 {
						at := r.started.Add(f.now.Sub(r.started).Truncate(cadence) - time.Duration(31-n)*cadence)
						if !at.Before(from) {
							if first.IsZero() {
								first = at
							}
							media += piece
						}
					}
					return media, first
				}
				for i := 1; i <= 60; i++ {
					at := time.Duration(i) * spacing
					f.sample(at, at*7/10)
					if s.capacityDecisions[0].MaxHeight != 0 {
						break
					}
				}
				if reduced := s.capacityDecisions[0].MaxHeight != 0; reduced != (cadence == piece) {
					t.Errorf("piece %v every %v, check every %v, reduced %t", piece, cadence, spacing, reduced)
				}
			}
		}
	}
}
