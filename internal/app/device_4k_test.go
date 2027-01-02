package app

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A viewer sees and changes only their own phones that Ether holds at 1080p,
// and the choice reaches playback for that viewer on that phone alone.
func TestViewerAllows4KOnOwnPhone(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Downloads.MaxHeight = 1080
		c.Clients.Overrides = []core.ClientCapabilityOverride{{Platform: "Android", Device: "Edited phone", Force: true, MaxHeight: 1080}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	phone := func(id, device string) core.ClientCaps {
		return core.ClientCaps{ClientID: id, Product: "Plezy", Platform: "Android", Device: device, DeviceName: id}
	}
	jellyfinID := frontend.PlaybackClientID("jellyfin", "tablet")
	for i, play := range []*core.PlaySession{
		{UserID: 7, Client: phone("mine", "Pixel 8")},
		{UserID: 7, Client: phone("edited", "Edited phone")},
		{UserID: 7, Client: core.ClientCaps{ClientID: "browser", Product: "Plex Web", Platform: "Chrome", DeviceName: "browser"}},
		{UserID: 7, Client: core.ClientCaps{ClientID: jellyfinID, Product: "Jellyfin Android", Platform: "Android", Device: "Pixel Tablet", DeviceName: "tablet"}},
		{UserID: 8, Client: phone("theirs", "Pixel 8")},
	} {
		play.ID, play.Key, play.BytesServed, play.Username, play.StartedAt = "play-"+play.Client.DeviceName, core.RatingKey(i+1), 10<<20, "viewer", time.Now()
		if err := a.stats.Record(ctx, play, false, ""); err != nil {
			t.Fatal(err)
		}
	}
	list, err := a.viewerDevices4K(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, d := range list.Devices {
		got[d.ID] = d.Allowed
	}
	if len(got) != 2 || list.Locked || list.DownloadMaxHeight != 1080 {
		t.Fatalf("list = %+v", list)
	}
	for _, id := range []string{"mine", jellyfinID} {
		if allowed, ok := got[id]; !ok || allowed {
			t.Fatalf("%s: listed=%t allowed=%t", id, ok, allowed)
		}
	}
	for _, id := range []string{"theirs", "edited", "browser", "made-up"} {
		if err := a.setViewerDevice4K(ctx, 7, id, true); !errors.Is(err, admin.ErrUnknownDevice4K) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	for _, id := range []string{"mine", jellyfinID} {
		if err := a.setViewerDevice4K(ctx, 7, id, true); err != nil {
			t.Fatal(err)
		}
	}

	held := phone("mine", "Pixel 8")
	held.Protocol, held.MaxHeight = "plex", 1080
	me, them := &core.User{ID: 7}, &core.User{ID: 8}
	if got := a.viewerDeviceCaps(me, held); got.MaxHeight != 2160 {
		t.Fatalf("own phone stayed at %d", got.MaxHeight)
	}
	if got := a.viewerDeviceCaps(them, held); got.MaxHeight != 1080 {
		t.Fatalf("another viewer got %d", got.MaxHeight)
	}
	// Jellyfin reports the plain device ID at playback.
	tablet := core.ClientCaps{Protocol: "jellyfin", ClientID: "tablet", Product: "Jellyfin Android", Platform: "Android", Device: "Pixel Tablet", MaxHeight: 1080}
	if got := a.viewerDeviceCaps(me, tablet); got.MaxHeight != 2160 {
		t.Fatalf("Jellyfin tablet stayed at %d", got.MaxHeight)
	}

	// An owner's limit for the whole app, set later, wins over the switch.
	setOverrides := func(list []core.ClientCapabilityOverride) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error { c.Clients.Overrides = list; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	setOverrides([]core.ClientCapabilityOverride{{Product: "Plezy", MaxHeight: 1080}})
	if got := a.viewerDeviceCaps(me, held); got.MaxHeight != 1080 {
		t.Fatalf("owner's app limit was lifted to %d", got.MaxHeight)
	}
	setOverrides(nil)
	if got := a.viewerDeviceCaps(me, held); got.MaxHeight != 2160 {
		t.Fatalf("phone stayed at %d without the owner's limit", got.MaxHeight)
	}

	if err := a.safety.Patch(ctx, 7, func(p *safety.Policy) error { p.Devices4KOff = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := a.viewerDeviceCaps(me, held); got.MaxHeight != 1080 {
		t.Fatalf("locked phone got %d", got.MaxHeight)
	}
	if err := a.setViewerDevice4K(ctx, 7, "mine", true); !errors.Is(err, safety.ErrDevices4KOff) {
		t.Fatalf("allowed while locked: %v", err)
	}
}
