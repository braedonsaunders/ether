package stats

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An app may ask for a stream after its play has stopped. History says so, but
// the request alone is no failed start. A start that somebody gave up on, or
// that failed for a reason of its own, still counts.
func TestLateStartAloneIsNoFailedStart(t *testing.T) {
	late := core.AttemptOutcome{State: core.AttemptRejected, Stage: "admission", Code: core.PlaybackAlreadyStoppedCode}
	gaveUp := core.AttemptOutcome{State: core.AttemptCanceled, Stage: "playback", Code: "canceled"}
	noRelease := core.AttemptOutcome{State: core.AttemptFailed, Stage: "admission", Code: "no_release"}
	problems := map[string]string{
		late.Code: core.ErrPlaybackAlreadyStopped.Error(), gaveUp.Code: core.AppStoppedWaiting, noRelease.Code: "no release found yet",
	}
	for _, tc := range []struct {
		name     string
		outcomes []core.AttemptOutcome
		want     int
	}{
		{"late request", []core.AttemptOutcome{late}, 0},
		{"repeated late request", []core.AttemptOutcome{late, late}, 0},
		{"gave up, then late request", []core.AttemptOutcome{gaveUp, late}, 1},
		{"late request told before giving up", []core.AttemptOutcome{late, gaveUp}, 1},
		{"late request, then no release", []core.AttemptOutcome{late, noRelease}, 1},
		{"no release, then late request", []core.AttemptOutcome{noRelease, late}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, now := t.Context(), time.Unix(100000, 0)
			svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
			t.Cleanup(func() { _ = svc.Close(context.Background()) })
			begin := now
			for i, outcome := range tc.outcomes {
				now = begin.Add(time.Duration(i) * time.Second)
				problem := problems[outcome.Code]
				elapsed := int64(0)
				p := core.PlaySession{
					ID: "refusal-" + string(rune('a'+i)), UserID: 1, Key: core.MovieKey(61), TitleName: "Test film", StartedAt: now,
					Client:         core.ClientCaps{ClientID: "player", Protocol: "plex", ClientAttemptID: "delivery"},
					AttemptOutcome: outcome, Experience: &core.PlayExperience{AttemptMS: &elapsed, StartFailure: problem},
				}
				if err := svc.recordRefusal(ctx, p, now, problem); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(time.Second)
			rows, err := svc.History(ctx, begin.Add(-time.Hour), now.Add(time.Hour), 1, 10)
			if err != nil || len(rows) != 1 || rows[0].Error == "" || rows[0].FailedStart != (tc.want == 1) {
				t.Fatalf("history = %+v, err %v, want one row with failedStart %t", rows, err, tc.want == 1)
			}
			overview, err := svc.Experience(ctx, 7)
			if err != nil || overview.Household.FailedStarts != tc.want || overview.Household.PreSessionFailures != tc.want {
				t.Fatalf("experience = %+v, err %v, want %d failed starts", overview.Household, err, tc.want)
			}
		})
	}
}

// The app's last question about a title it has just played is a leftover, also
// when a late request for the same stream was told first.
func TestLeftoverAfterLateStartIsNoFailedStart(t *testing.T) {
	ctx, now := t.Context(), time.Unix(100000, 0)
	svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	device := core.ClientCaps{ClientID: "player", Protocol: "plex", ClientAttemptID: "delivery"}
	begin := now
	now = begin.Add(20 * time.Minute)
	if err := svc.Record(ctx, &core.PlaySession{
		ID: "watched", UserID: 1, Key: core.MovieKey(61), ClientID: "player", Client: device, StartedAt: begin, LastActive: now,
		BytesServed: viewingMinBytes, Watched: 19 * time.Minute,
		Experience: &core.PlayExperience{Requested: true, RequestedAt: begin, Pictured: true, PicturedAt: begin.Add(time.Second)},
	}, true, ""); err != nil {
		t.Fatal(err)
	}
	atOnce, elapsed := int64(0), int64(200)
	late := core.PlaySession{ID: "refusal-late", UserID: 1, Key: core.MovieKey(61), Client: device, StartedAt: now,
		AttemptOutcome: core.AttemptOutcome{State: core.AttemptRejected, Code: core.PlaybackAlreadyStoppedCode},
		Experience:     &core.PlayExperience{AttemptMS: &atOnce, StartFailure: core.ErrPlaybackAlreadyStopped.Error()}}
	if err := svc.recordRefusal(ctx, late, now, late.Experience.StartFailure); err != nil {
		t.Fatal(err)
	}
	dropped := core.PlaySession{ID: "refusal-dropped", UserID: 1, Key: core.MovieKey(61), Client: device, StartedAt: now,
		AttemptOutcome: core.AttemptOutcome{State: core.AttemptCanceled, Code: "canceled"},
		Experience:     &core.PlayExperience{AttemptMS: &elapsed, StartFailure: core.AppStoppedWaiting}}
	if err := svc.recordRefusal(ctx, dropped, now.Add(200*time.Millisecond), core.AppStoppedWaiting); err != nil {
		t.Fatal(err)
	}
	overview, err := svc.Experience(ctx, 7)
	if err != nil || overview.Household.Plays != 1 || overview.Household.FailedStarts != 0 {
		t.Fatalf("experience = %+v, err %v", overview.Household, err)
	}
}
