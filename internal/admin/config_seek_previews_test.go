package admin

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// A change that does not name the setting leaves it alone, Off too.
func TestSeekPreviewsNearbyInAChange(t *testing.T) {
	for _, c := range []struct {
		before int
		body   string
		want   int
	}{
		{0, `{"fastStart":false}`, 0},
		{10, `{"fastStart":false}`, 10},
		{10, `{"seekPreviewsNearby":0}`, 0},
		{0, `{"seekPreviewsNearby":10}`, 10},
	} {
		prev := config.Defaults(t.TempDir())
		prev.Transcode.SeekPreviewsNearby = c.before
		next, problems, err := mergeConfigSection(prev, "transcode", []byte(c.body))
		if err != nil || len(problems) != 0 || next.Transcode.SeekPreviewsNearby != c.want {
			t.Errorf("%d and %s: %d, %v, %v, want %d", c.before, c.body, next.Transcode.SeekPreviewsNearby, problems, err, c.want)
		}
	}
}
