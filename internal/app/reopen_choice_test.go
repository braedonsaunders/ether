package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

// Exercise the broker contract with a repeated client session ID. Jellyfin
// and Vela currently omit it in their HTTP play requests.
func TestReopenedAutoChoice(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "vela", "silo"} {
		t.Run(string(protocol), func(t *testing.T) {
			ctx := sessions.WithPreparationCompletion(core.WithPlaybackDelivery(t.Context()))
			w := startWorldWithMedia(t, Options{FixtureMedia: episodeCopies{startMedia{newLocalClientsRemoteMedia()}}})
			w.title(core.ShowKey(9201), "Show Drama", "Drama")
			key := w.listedEpisode(1)
			b := w.frontends.broker
			device := core.Device{ID: "dev-" + string(protocol)}
			access := frontend.SessionAccess{Viewer: w.viewer, Device: device, Protocol: protocol}
			req := frontend.PlanRequest{Viewer: w.viewer, Device: device, Protocol: protocol, Item: key,
				Intent: frontend.PlayIntent{ClientSessionID: "11111111-2222-4333-8444-555555555555", Options: core.DecideOptions{DirectPlay: true, AudioStream: -1, SubtitleStream: -1}}}
			open := func() string {
				t.Helper()
				p, err := b.Plan(ctx, req)
				if err != nil {
					t.Fatal("plan", err)
				}
				s, err := b.Open(ctx, frontend.OpenRequest{Viewer: w.viewer, Device: device, Protocol: protocol, PlanID: p.ID})
				if err != nil {
					t.Fatal("open", err)
				}
				if _, err := b.StartStream(ctx, access, s.ID, frontend.StreamRequest{Format: frontend.StreamDirect}); err != nil {
					t.Fatal("start", err)
				}
				return s.ID
			}
			watch := func(id string, picked bool) string {
				t.Helper()
				play := b.PlayIDFor(id)
				for n := 1; n <= 6; n++ {
					w.playback.PlaybackSessionProgress(play, time.Duration(n)*time.Minute, "playing")
				}
				return w.checkEpisodeChoice(protocol, key, picked)
			}
			first := open()
			release := watch(first, false)
			again := open()
			if got := watch(again, false); got != release {
				t.Fatalf("reopened %q, want %q", got, release)
			}
			other := "9201-1-1"
			if other == release {
				other += "-two"
			}
			handles, err := sessions.NewVersionHandles(w.db, b, protocol, w.cfg.DerivedKey("ether-version-id-v1"))
			if err != nil {
				t.Fatal(err)
			}
			handle, err := handles.Issue(ctx, frontend.VersionScope{Viewer: w.viewer, Device: device, Protocol: protocol}, key, core.VersionSlotSelector{Kind: "alternative"}.ID())
			if err != nil {
				t.Fatal("issue", err)
			}
			if _, err := b.SwitchVersion(ctx, access, again, handle, 0); err != nil {
				t.Fatal("switch", err)
			}
			if got := watch(again, true); got != other {
				t.Fatalf("picked %q, opened %q", other, got)
			}
		})
	}
}
