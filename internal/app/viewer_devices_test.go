package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// plexKeys are the hashes of the credentials plex.tv names.
type plexKeys map[string]bool

func (k plexKeys) named(context.Context, []string) (map[string]bool, error) { return k, nil }

func TestViewerDevicesListWhatConnected(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(2_000_000_000, 0)
	devices := newViewerDevices(db, slog.New(slog.NewTextHandler(io.Discard, nil)), plexKeys{}.named, func() time.Time { return now })
	tv := frontend.Device{ID: "tv", DeviceName: "Projector TV", Product: "Plex for Android (TV)", Version: "10.1"}
	devices.observe(7, "plex", frontend.Device{ID: "old", DeviceName: "Attic TV"}, "token")
	now = now.Add(20 * 24 * time.Hour)
	devices.observe(7, "plex", tv, "token")
	// A family TV stays on the list of everyone who uses it.
	devices.observe(8, "plex", tv, "token")
	devices.observe(7, "plex", frontend.Device{DeviceName: "no identifier"}, "token")
	now = now.Add(time.Minute)
	devices.observe(7, "plex", frontend.Device{ID: "phone", DeviceName: "iPhone", Product: "Plex for iOS"}, "token")
	// An app update shows at once, also from a request that says less.
	devices.observe(7, "plex", frontend.Device{ID: "tv", Version: "10.2"}, "token")

	check := func(when string) {
		t.Helper()
		got, err := devices.list(t.Context(), 7)
		if err != nil {
			t.Fatal(when, err)
		}
		if len(got) != 3 || got[0].DeviceID != "phone" || got[1].DeviceID != "tv" || got[2].DeviceID != "old" {
			t.Fatalf("%s: %+v", when, got)
		}
		if v := got[1]; v.Hash != "" || v.Surface != "plex" || v.Client != "Projector TV" || v.Product != "Plex for Android (TV)" || v.Version != "10.2" || v.LastUsed != now.UnixMilli() {
			t.Fatalf("%s: %+v", when, v)
		}
		if other, err := devices.list(t.Context(), 8); err != nil || len(other) != 1 || other[0].Version != "10.1" {
			t.Fatalf("%s: other viewer %+v %v", when, other, err)
		}
	}
	check("before the writes settle")
	devices.Close()
	check("from the database")

	now = now.Add(15 * 24 * time.Hour)
	if got, err := devices.list(t.Context(), 7); err != nil || len(got) != 2 {
		t.Fatalf("a device that stopped connecting is still listed: %+v %v", got, err)
	}
	if n, err := devices.prune(t.Context()); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
}

func TestViewerDevicesDropADeviceWhoseSignInWasRefused(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(2_000_000_000, 0)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := func() time.Time { return now }
	tv := frontend.Device{ID: "tv", DeviceName: "Projector TV"}
	// step runs what one server process saw and returns what is listed after it.
	step := func(run func(*viewerDevices)) int {
		t.Helper()
		devices := newViewerDevices(db, log, plexKeys{}.named, clock)
		run(devices)
		devices.Close()
		now = now.Add(2 * time.Minute)
		got, err := devices.list(t.Context(), 7)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if n := step(func(d *viewerDevices) { d.observe(7, "plex", tv, "first") }); n != 1 {
		t.Fatalf("listed %d devices", n)
	}
	if n := step(func(d *viewerDevices) {
		d.refuse("plex", "tv", "a guess")
		d.refuse("plex", "tv", "")
		d.refuse("plex", "phone", "first")
		d.refuse("emby", "tv", "first")
	}); n != 1 {
		t.Fatal("a credential the device does not use took it off the list")
	}
	if n := step(func(d *viewerDevices) { d.refuse("plex", "tv", "first") }); n != 0 {
		t.Fatal("a device whose sign-in was refused is still listed")
	}
	if n := step(func(d *viewerDevices) { d.observe(7, "plex", tv, "second") }); n != 1 {
		t.Fatal("a device that signed in again is not listed")
	}
	if n := step(func(d *viewerDevices) { d.refuse("plex", "tv", "first") }); n != 1 {
		t.Fatal("the old credential took a signed-in device off the list")
	}
}

func TestViewerDevicesFollowPlexKeys(t *testing.T) {
	db := store.OpenTest(t)
	keys := plexKeys{auth.HashToken("tv key"): true, auth.HashToken("phone key"): true}
	devices := newViewerDevices(db, slog.New(slog.NewTextHandler(io.Discard, nil)), keys.named, nil)
	devices.observe(7, "plex", frontend.Device{ID: "tv"}, "tv key")
	devices.observe(7, "plex", frontend.Device{ID: "phone"}, "phone key")
	// Accepted by asking plex.tv about the account, so it is in no list.
	devices.observe(7, "plex", frontend.Device{ID: "tablet"}, "account key")
	devices.Close()
	check := func(when string, want ...string) {
		t.Helper()
		got, err := devices.list(t.Context(), 7)
		if err != nil {
			t.Fatal(when, err)
		}
		var ids []string
		for _, v := range got {
			ids = append(ids, v.DeviceID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, want) {
			t.Fatalf("%s: listed %v, want %v", when, ids, want)
		}
	}
	check("signed in", "phone", "tablet", "tv")
	delete(keys, auth.HashToken("tv key"))
	check("after the TV signed out", "phone", "tablet")
	// plex.tv left the key out once by mistake.
	keys[auth.HashToken("tv key")] = true
	check("once plex.tv names the key again", "phone", "tablet", "tv")

	// The owner's list asks plex.tv first, and stands when it does not answer.
	got, err := devices.listFresh(t.Context(), 7, func(context.Context) error { return errors.New("offline") })
	if err != nil || len(got) != 3 {
		t.Fatalf("plex.tv offline: %+v %v", got, err)
	}
	got, err = devices.listFresh(t.Context(), 7, func(context.Context) error {
		delete(keys, auth.HashToken("phone key"))
		return nil
	})
	if err != nil || len(got) != 2 {
		t.Fatalf("after the phone signed out: %+v %v", got, err)
	}
}
