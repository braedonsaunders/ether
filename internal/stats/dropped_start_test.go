package stats

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

// When a film ends, an app may ask for it once more and drop the question at
// once. That is not a play the viewer missed. A viewer who presses Play later
// and gives up is.
func TestAQuestionDroppedAsTheFilmEndsIsNoFailedPlay(t *testing.T) {
	start := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	end := start.Add(27*time.Minute + 31*time.Second)
	for _, tc := range []struct {
		name    string
		asked   time.Time
		device  string
		waited  time.Duration
		wantRow bool
	}{
		{"asked before the stop", end.Add(-20 * time.Millisecond), "tv", 55 * time.Millisecond, false},
		{"asked after the stop", end.Add(20 * time.Millisecond), "tv", 55 * time.Millisecond, false},
		{"pressed again later", end.Add(20 * time.Second), "tv", 25 * time.Second, true},
		{"on another device", end.Add(20 * time.Millisecond), "phone", 55 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, now := t.Context(), start
			svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
			play := func(id, device string, at time.Time) core.PlaySession {
				return core.PlaySession{ID: id, UserID: 7, Key: core.MovieKey(61), StartedAt: at,
					Client:     core.ClientCaps{ClientID: device, Protocol: "plex"},
					Experience: &core.PlayExperience{Requested: true, RequestedAt: at}}
			}
			film := play("film", "tv", start)
			film.Experience.Pictured, film.Experience.PicturedAt = true, start.Add(time.Second)
			if err := svc.Record(ctx, &film, false, ""); err != nil {
				t.Fatal(err)
			}
			now, film.Watched = end, 27*time.Minute
			if err := svc.Record(ctx, &film, true, ""); err != nil {
				t.Fatal(err)
			}
			asked := play("asked", tc.device, tc.asked)
			asked.Experience.StartFailure = core.AppStoppedWaiting
			left := tc.asked.Add(tc.waited)
			now = left.Add(30 * time.Second)
			svc.ObservePlayback(playback.Event{Kind: "stop", At: left, Session: &asked})

			rows, err := svc.History(ctx, start, now.Add(time.Second), 7, 10)
			if err != nil {
				t.Fatal(err)
			}
			failed := 0
			for _, r := range rows {
				if r.FailedStart {
					failed++
				}
			}
			if (failed == 1) != tc.wantRow || len(rows) != 1+failed {
				t.Fatalf("failed plays = %d of %d rows, want one: %t", failed, len(rows), tc.wantRow)
			}
		})
	}
}
