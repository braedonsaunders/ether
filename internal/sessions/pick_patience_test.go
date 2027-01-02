package sessions

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// hangingPick opens the picked release after a while, or never, and Auto at once.
type hangingPick struct {
	*sourceChangedPlayback
	opensAfter time.Duration
	arrives    bool
	disk       bool // it is an own file, and its disk wakes up meanwhile
	silent     bool // a copy of the title sent nothing a moment ago
	noted      bool
}

func (p *hangingPick) CopySilent(*core.User, core.RatingKey, core.ClientCaps) bool {
	return p.silent || p.noted
}
func (p *hangingPick) NoteReleaseSilent(_ *core.User, _ core.RatingKey, _ core.ClientCaps, r core.Release) {
	p.noted = r.ID == "picked"
}

func (p *hangingPick) SourceArriving(*core.User, core.RatingKey, core.ClientCaps) (arriving, disk bool) {
	return p.arrives, p.disk
}

func (p *hangingPick) PrepareSurface(ctx context.Context, v *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if exact {
		if p.opensAfter == 0 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.opensAfter):
		}
	}
	return p.sourceChangedPlayback.PrepareSurface(ctx, v, key, caps, release, exact)
}

// Jellyfin, Emby, Vela and Silo: a picked version that does not open gives way in the same
// press, after a few seconds when another version is ready. One that delivers has its time.
func TestAPickedVersionHasItsTimeAndThenGivesWay(t *testing.T) {
	for _, tc := range []struct {
		name       string
		other      string
		opensAfter time.Duration
		arrives    bool
		disk       bool
		plays      string
		after      time.Duration
	}{
		{"it hangs and another one is ready", "ready", 0, false, false, "fallback-release", frontend.PickedSilentWait},
		{"it hangs and nothing is known to be ready", "unknown", 0, false, false, "fallback-release", frontend.PickedVersionWait},
		{"it hangs and only a much smaller one is ready", "small", 0, false, false, "fallback-release", frontend.PickedVersionWait},
		{"it hangs and only a broken one is there", "broken", 0, false, false, "fallback-release", frontend.PickedVersionWait},
		{"it hangs like another one before", "silent", 0, false, false, "fallback-release", frontend.SilentTitleWait},
		{"it delivers slowly", "ready", 7 * time.Second, true, false, "picked", 7 * time.Second},
		{"it opens", "ready", time.Second, false, false, "picked", time.Second},
		{"its disk sleeps", "ready", 12 * time.Second, false, true, "picked", 12 * time.Second},
		{"its disk sleeps and nothing is known to be ready", "unknown", 12 * time.Second, false, true, "picked", 12 * time.Second},
		{"its disk hangs", "ready", 0, false, true, "fallback-release", core.LocalStartupLimit + frontend.PickedSilentWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				// Opened here: a connection holds timers, and those can't leave held time.
				db := store.OpenTest(t)
				active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
				bus := NewEventBus(nil, active)
				playback := &hangingPick{sourceChangedPlayback: &sourceChangedPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, exactRelease: "picked"}, opensAfter: tc.opensAfter, arrives: tc.arrives, disk: tc.disk, silent: tc.other == "silent"}
				slot := core.ReleaseVariant{ID: core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUiLCJvIjoxfQ", Availability: core.VersionFetch, Release: core.Release{ID: "fallback-release", Info: core.ReleaseInfo{Height: 1080}}}
				if tc.other != "unknown" {
					slot.Availability = core.VersionCached
				}
				if tc.other == "small" {
					slot.Release.Info.Height = 480
				}
				broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, DB: db, Events: bus, Playback: playback, Transcoder: fakeBrokerTranscoder{},
					Progress: &fakeProgress{}, ActiveViewer: active,
					CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
					BitrateLimit: func(*core.Viewer) int { return 0 },
					OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
					Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
						return &core.Title{Key: k}, nil
					},
					ProjectVersionSlots: func(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
						return []core.ReleaseVariant{slot}, nil
					},
					LookupVersionRelease: func(context.Context, core.RatingKey, string) (core.Release, bool) {
						return core.Release{ID: "picked", Info: core.ReleaseInfo{Height: 2160}}, true
					},
					VersionSourceUnavailable: func(_ core.RatingKey, r core.Release) bool {
						return tc.other == "broken" && r.ID == slot.Release.ID
					},
					Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
						return []core.ReleaseVariant{{ID: "picked"}, slot}, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					broker.Close(context.Background())
					bus.Close()
					time.Sleep(time.Hour) // for what ends with its next tick
				}()
				service, err := NewVersionHandles(db, broker, "jellyfin", testVersionKey)
				if err != nil {
					t.Fatal(err)
				}
				viewer, device, item := &core.Viewer{ID: 1}, core.Device{ID: "tv"}, core.MovieKey(1)
				handle, err := service.Issue(ctx, frontend.VersionScope{Viewer: viewer, Device: device, Protocol: "jellyfin"}, item, "picked")
				if err != nil {
					t.Fatal(err)
				}
				press := func() (frontend.PlayPlan, error) {
					return broker.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", Item: item, Version: handle, ResolvedRelease: "picked",
						Intent: frontend.PlayIntent{ExactVersion: true, AllowVersionFallback: true, ViewerPlay: true, Options: core.DecideOptions{DirectPlay: true}}})
				}
				pressed := time.Now()
				plan, err := press()
				if took := time.Since(pressed); err != nil || plan.ReleaseID != tc.plays || took != tc.after {
					t.Fatalf("plays %q after %s, want %s after %s: %v", plan.ReleaseID, took, tc.plays, tc.after, err)
				}
				gaveUp := tc.plays != "picked" && !tc.disk
				if playback.noted != gaveUp {
					t.Errorf("noted as silent: %t, want %t", playback.noted, gaveUp)
				}
				if !gaveUp {
					return
				}
				pressed = time.Now()
				plan, err = press()
				if took := time.Since(pressed); err != nil || plan.ReleaseID != tc.plays || took != frontend.SilentTitleWait {
					t.Errorf("the second press plays %q after %s: %v", plan.ReleaseID, took, err)
				}
				time.Sleep(5 * time.Second)
				playback.opensAfter = time.Second
				plan, err = press()
				if err != nil || plan.ReleaseID != "picked" {
					t.Errorf("it opens again, but the third press plays %q: %v", plan.ReleaseID, err)
				}
			})
		})
	}
}
