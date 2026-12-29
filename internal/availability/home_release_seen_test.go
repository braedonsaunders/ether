package availability

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A listed home release counts, a cinema recording does not.
func TestHomeReleaseSeen(t *testing.T) {
	x, ctx := setup(t), t.Context()
	title := x.cat.titles[core.MovieKey(1)]
	title.Released = x.now.AddDate(0, 0, -45)
	for _, tc := range []struct {
		name string
		want bool
	}{{"Film.2020.1080p.HDCAM.x264-GRP", false}, {"Film.2020.1080p.WEB-DL.H264-GRP", true}} {
		if err := x.s.RecordSearch(ctx, &title, []core.Release{{ID: tc.name, Name: tc.name, Protocol: core.ProtocolTorrent}}); err != nil {
			t.Fatal(err)
		}
		if seen, err := x.s.HomeReleaseSeen(ctx, title.Key); err != nil || seen != tc.want {
			t.Errorf("%s: seen %v, %v", tc.name, seen, err)
		}
	}
	if seen, err := x.s.HomeReleaseSeen(ctx, core.MovieKey(2)); err != nil || seen {
		t.Errorf("another film: seen %v, %v", seen, err)
	}
}
