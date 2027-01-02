package stats

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Some apps never tell where they are in a film, or only with their stop. What History says
// of them is judged by what was delivered, and a stop takes no failure of the source away.
// An app that does tell shows that a picture stood still.
func TestHistoryOfAppsThatTellNoPosition(t *testing.T) {
	gone := core.AttemptOutcome{State: core.AttemptFailed, Stage: "playback", Code: "source_unavailable", Detail: "the source is away"}
	left := core.AttemptOutcome{State: core.AttemptCanceled, Stage: "playback", Code: "canceled"}
	for _, app := range []string{"plex", "jellyfin", "emby", "silo", "vela", "dlna"} {
		for _, told := range []bool{false, true} {
			for _, c := range []struct {
				name            string
				served, lost    bool
				stopTells       bool // the stop brings the first position
				failed, failing bool // a failed start; a failure
			}{
				{name: "ran and stopped", served: true},
				{name: "ran and stopped with a position", served: true, stopTells: true},
				{name: "server lost", served: true, lost: true, failed: told, failing: true},
				{name: "server lost, and the stop has a position", served: true, lost: true, stopTells: true, failing: true},
				{name: "no picture", failed: true},
			} {
				if app == "dlna" && (told || !c.served) {
					continue // it has no reports, and nothing says that a picture is waited for
				}
				t.Run(fmt.Sprintf("%s/told=%v/%s", app, told, c.name), func(t *testing.T) {
					ctx, now := t.Context(), time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
					began := now
					svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
					defer svc.Close(context.Background())
					p := core.PlaySession{ID: "play", UserID: 7, Key: core.MovieKey(61), StartedAt: now, BytesServed: 60 << 20, StartupMediaServed: c.served,
						Client: core.ClientCaps{ClientID: "tv", Protocol: core.Protocol(app)}}
					if app != "dlna" {
						p.Experience = &core.PlayExperience{Requested: true, RequestedAt: now, StartTime: -1, PositionTold: told}
						if told && c.served {
							p.Experience.Pictured, p.Experience.PicturedAt = true, now
							if !c.lost {
								p.Watched = time.Minute
							}
						}
					}
					record := func(ended bool, problem string) {
						t.Helper()
						now = now.Add(time.Minute)
						if err := svc.Record(ctx, &p, ended, problem); err != nil {
							t.Fatal(err)
						}
					}
					record(false, "")
					if c.lost {
						p.AttemptOutcome = gone
						record(false, gone.Detail)
						p.AttemptOutcome = core.AttemptOutcome{}
					}
					if c.stopTells {
						p.Watched = 2 * time.Minute
					}
					want := core.AttemptOutcome{State: core.AttemptSucceeded, Stage: "playback"}
					problem := ""
					switch {
					case c.failing:
						want, problem = gone, gone.Detail
					case !c.served:
						want, problem = left, core.AppStoppedWaiting
						p.Experience.StartFailure = core.AppStoppedWaiting
					}
					record(true, "")
					rows, err := svc.History(ctx, began, now.Add(time.Second), 7, 10)
					if err != nil || len(rows) != 1 {
						t.Fatalf("history %+v, %v", rows, err)
					}
					if r := rows[0]; r.FailedStart != c.failed || r.Error != problem || r.AttemptOutcome.State != want.State || r.AttemptOutcome.Code != want.Code {
						t.Fatalf("failed start=%v, error %q, outcome %+v; want %v, %q, %+v", r.FailedStart, r.Error, r.AttemptOutcome, c.failed, problem, want)
					}
				})
			}
		}
	}
}
