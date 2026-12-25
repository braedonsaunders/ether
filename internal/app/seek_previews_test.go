package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestPreviewsAheadSpacing(t *testing.T) {
	var c config.Config
	for seconds, want := range map[int]time.Duration{0: 0, 10: 10 * time.Second, 30: 30 * time.Second, 60: time.Minute,
		-10: 0, 5: 0, 20: 0, 120: 0} {
		c.Transcode.SeekPreviewsNearby = seconds
		if got := previewsAheadSpacing(c); got != want {
			t.Errorf("%d in the file: %s, want %s", seconds, got, want)
		}
	}
}

func TestPreviewsWholeFilm(t *testing.T) {
	var c config.Config
	for minutes, want := range map[int]time.Duration{0: 0, 1: time.Minute, 2: 2 * time.Minute, 5: 5 * time.Minute, -1: 0, 3: 0, 60: 0} {
		c.Transcode.SeekPreviewsWholeFilm = minutes
		if got := previewsWholeFilm(c); got != want {
			t.Errorf("%d in the file: %s, want %s", minutes, got, want)
		}
	}
}
