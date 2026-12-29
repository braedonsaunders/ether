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
		limited        int
		want           slog.Level
	}{
		{"its source is late", 0.6, 50 * time.Second, 0, needs, 1, slog.LevelInfo},
		{"its player fills the buffer", 5, 55 * time.Second, 0, needs, 1, slog.LevelDebug},
		{"a passage needs more than the line gives", 2.5, 60 * time.Second, 0, needs, 2, slog.LevelInfo},
		{"it was told already", 2.5, 60 * time.Second, 0, needs, 3, slog.LevelDebug},
		{"its player takes no more", 1, 0, 58 * time.Second, needs, 0, slog.LevelDebug},
		{"nobody knows its rate", 0.6, 50 * time.Second, 0, 0, 1, slog.LevelDebug},
	} {
		d := deliveryTimes{bytes: int64(tc.sent * needs * 60), source: tc.source, player: tc.player, limited: tc.limited}
		if got := d.level(time.Minute, tc.needs); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
