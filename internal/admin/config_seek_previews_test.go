package admin

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// A change that does not name the switch leaves it alone, off too.
func TestSeekPreviewsAheadInAChange(t *testing.T) {
	for _, c := range []struct {
		before bool
		body   string
		want   bool
	}{
		{false, `{"fastStart":false}`, false},
		{true, `{"fastStart":false}`, true},
		{true, `{"seekPreviewsAhead":false}`, false},
		{false, `{"seekPreviewsAhead":true}`, true},
	} {
		prev := config.Defaults(t.TempDir())
		prev.Transcode.SeekPreviewsAhead = c.before
		next, problems, err := mergeConfigSection(prev, "transcode", []byte(c.body))
		if err != nil || len(problems) != 0 || next.Transcode.SeekPreviewsAhead != c.want {
			t.Errorf("%v and %s: %v, %v, %v, want %v", c.before, c.body, next.Transcode.SeekPreviewsAhead, problems, err, c.want)
		}
	}
}
