package stats

import (
	"database/sql"
	"errors"
	"fmt"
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

// The stop is reported after the preparation grace period. Its timestamps
// still describe the request and the moment the app dropped it.
func TestPlexDroppedReadAfterEpisodeChange(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	for i, tc := range []struct {
		name           string
		after, playing int
		failed         bool
	}{
		{"13s", 13, 1, false},
		{"14s first", 14, 1, false},
		{"14s second", 14, 1, false},
		{"16s", 16, 1, false},
		{"26s", 26, 10, false},
		{"boundary", 30, 1, false},
		{"outside window", 31, 1, true},
		{"replay", 14, 1, true},
		{"different version", 14, 4, true},
		{"same version", 14, 4, false},
		{"first attempt at another film", 14, 1, true},
		{"another device", 14, 1, true},
		{"another viewer", 14, 1, true},
		{"no identifier", 14, 1, true},
		{"IP fallback", 14, 1, true},
		{"picture after request", 14, 1, true},
		{"synthetic identity", 14, 1, true},
		{"later start", 14, -1, true},
		{"paused", 14, 1, true},
		{"preparing", 14, 1, true},
		{"long wait", 14, 1, true},
		{"stopped", 14, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			asked := end.Add(time.Duration(tc.after) * time.Second)
			now := end
			svc := New(db, Options{Now: func() time.Time { return now }})
			defer svc.Close(ctx)
			device := "lg-tv"
			if tc.name == "IP fallback" {
				device = "192.0.2.1"
			}
			if tc.name == "no identifier" {
				device = ""
			}
			// Native Plex reads sharing a viewer, token and peer get the same
			// synthetic value even when they come from different devices.
			if tc.name == "synthetic identity" {
				device = "native-1234567890abcdef"
			}
			viewer := int64(i + 1)
			play := func(id string, n int, at time.Time) core.PlaySession {
				return core.PlaySession{ID: fmt.Sprintf("%d-%s", i, id), UserID: viewer, Key: core.EpisodeKey(61, 1, n), StartedAt: at,
					Client:     core.ClientCaps{ClientID: device, Protocol: "plex", Platform: "webOS"},
					Experience: &core.PlayExperience{Requested: true, RequestedAt: at}}
			}
			watched := 27 * time.Minute
			if tc.name == "different version" {
				watched = 5 * time.Second
			}
			old := play("old", 1, end.Add(-watched))
			old.Watched = watched
			if tc.name == "different version" || tc.name == "same version" {
				old.VersionPick = "original"
				old.Info.Duration = 27 * time.Minute
			}
			if err := svc.Record(ctx, &old, true, ""); err != nil {
				t.Fatal(err)
			}
			now = asked.Add(-time.Duration(tc.playing) * time.Second)
			next := play("next", 2, now)
			next.ViewerState = "playing"
			next.Experience.Pictured = true
			next.Experience.PicturedAt = now
			wait := time.Duration(200+i%2*100) * time.Millisecond
			switch tc.name {
			case "picture after request":
				next.Experience.PicturedAt = asked.Add(time.Second)
			case "another device":
				next.Client.ClientID = "other"
			case "another viewer":
				next.UserID += 100
			case "paused":
				next.ViewerState = "paused"
			case "preparing":
				next.ViewerState = ""
				next.Experience.Pictured = false
			case "long wait":
				wait = 5 * time.Second
			}
			if tc.name != "replay" {
				if err := svc.Record(ctx, &next, tc.name == "stopped", ""); err != nil {
					t.Fatal(err)
				}
			}
			dropped := play("dropped", 1, asked)
			switch tc.name {
			case "different version":
				dropped.VersionPick = "alternate"
				wait = 200 * time.Millisecond
			case "same version":
				dropped.VersionPick = old.VersionPick
			case "first attempt at another film":
				dropped.Key = core.MovieKey(93)
			}
			now = asked.Add(wait + 30*time.Second)
			dropped.Experience.StartFailure = core.AppStoppedWaiting
			svc.ObservePlayback(playback.Event{Kind: "stop", At: asked.Add(wait), Session: &dropped})
			rows, err := svc.History(ctx, end.Add(-time.Hour), now.Add(time.Second), viewer, 10)
			if err != nil {
				t.Fatal(err)
			}
			failures := 0
			for _, row := range rows {
				if row.FailedStart {
					failures++
					if row.Key != int64(dropped.Key) || row.Error != core.AppStoppedWaiting {
						t.Fatalf("unexpected failure: %+v", row)
					}
				}
			}
			if failures != store.BoolInt(tc.failed) {
				t.Fatalf("got %d failures in History, want failure %t: %+v", failures, tc.failed, rows)
			}
			var clientID string
			err = db.QueryRowContext(ctx, "SELECT playback_client_id FROM stats_plays WHERE id=? AND start_failed=1", refusalRowPrefix+dropped.ID).Scan(&clientID)
			if !tc.failed {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("leftover read recorded as failed start, client=%q, err=%v", clientID, err)
				}
			} else if err != nil || clientID != device {
				t.Fatalf("failed start client=%q, want %q, err=%v", clientID, device, err)
			}
		})
	}
}
