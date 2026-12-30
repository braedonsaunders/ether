package playback

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Only a copy that can still be tried and needs no news server is one to go on
// with while the news server can't be reached.
func TestPlaysElsewhere(t *testing.T) {
	news := core.Release{ID: "news", Protocol: core.ProtocolUsenet}
	torrent := core.Release{ID: "torrent", Protocol: core.ProtocolTorrent}
	h := newHarness(t, nil, nil, withPlaybackDB)
	for _, tc := range []struct {
		name       string
		alternates []core.Release
		tried      []string
		down       bool
		rejected   bool
		want       bool
	}{
		{name: "none"},
		{name: "only on the news server", alternates: []core.Release{news}},
		{name: "a torrent", alternates: []core.Release{news, torrent}, want: true},
		{name: "a torrent that was tried", alternates: []core.Release{news, torrent}, tried: []string{"torrent"}},
		{name: "a torrent whose service is down", alternates: []core.Release{news, torrent}, down: true},
		{name: "a torrent that didn't open", alternates: []core.Release{news, torrent}, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.m.deps.UnreachableRelease = func(core.Release) error {
				if tc.down {
					return errors.New("down")
				}
				return nil
			}
			s := preferenceSession(h)
			s.alternates, s.tried = tc.alternates, tc.tried
			s.openFailures = nil
			if tc.rejected {
				s.openFailures = map[string]bool{"torrent": true}
			}
			if got := h.m.playsElsewhere(s); got != tc.want {
				t.Errorf("another copy to go on with: %v, want %v", got, tc.want)
			}
		})
	}
}
