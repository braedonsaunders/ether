package playback

import (
	"log/slog"
	"testing"
	"time"
)

func TestOnlyAFilmThatGotTooLittleIsToldAtTheOrdinaryLevel(t *testing.T) {
	const needs = 75e6 / 8 // bytes a second
	for _, tc := range []struct {
		name           string
		sent           float64 // times what the film needs
		source, player time.Duration
		needs          float64
		want           slog.Level
	}{
		{"its source is late", 0.6, 50 * time.Second, 0, needs, slog.LevelInfo},
		{"its player fills the buffer", 5, 55 * time.Second, 0, needs, slog.LevelDebug},
		{"its player takes no more", 1, 0, 58 * time.Second, needs, slog.LevelDebug},
		{"nobody knows its rate", 0.6, 50 * time.Second, 0, 0, slog.LevelDebug},
	} {
		d := deliveryTimes{bytes: int64(tc.sent * needs * 60), source: tc.source, player: tc.player}
		if got := d.level(time.Minute, tc.needs); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
