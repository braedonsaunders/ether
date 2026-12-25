package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/braedonsaunders/ether/internal/appprefs"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type fakeAppSettings struct {
	doc    appprefs.Document
	stored bool
	saves  int
}

func (f *fakeAppSettings) AppSettings(context.Context, int64) (appprefs.Reply, error) {
	return appprefs.Reply{Settings: f.doc, Stored: f.stored}, nil
}

func (f *fakeAppSettings) SaveAppSettings(_ context.Context, _ int64, change json.RawMessage) (appprefs.Reply, error) {
	next, err := appprefs.Patch(f.doc, change, false)
	if err != nil {
		return appprefs.Reply{}, err
	}
	f.doc, f.stored = next, true
	f.saves++
	return appprefs.Reply{Settings: next, Stored: true}, nil
}

func TestUserShowsAppSettings(t *testing.T) {
	doc := appprefs.Default()
	doc.AutoplayNext = false
	doc.SkipIntro = "automatic"
	doc.StreamingQualityWifi = "720p"
	for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			i := &instance{protocol: protocol, host: frontend.Host{AppSettings: &fakeAppSettings{doc: doc}}}
			user := i.userDTO(httptest.NewRequest("GET", "/", nil), &frontend.Viewer{ID: 1})
			cfg := user["Configuration"].(map[string]any)
			policy := user["Policy"].(map[string]any)
			if cfg["EnableNextEpisodeAutoPlay"] != false {
				t.Fatalf("EnableNextEpisodeAutoPlay = %#v", cfg["EnableNextEpisodeAutoPlay"])
			}
			if policy["RemoteClientBitrateLimit"] != 4_000_000 {
				t.Fatalf("RemoteClientBitrateLimit = %#v", policy["RemoteClientBitrateLimit"])
			}
			want := any(nil)
			if protocol == "emby" {
				want = "AutoSkip"
			}
			if cfg["IntroSkipMode"] != want {
				t.Fatalf("IntroSkipMode = %#v, want %#v", cfg["IntroSkipMode"], want)
			}
		})
	}
}

func TestAppSettingsNeverRaiseTheOwnersCap(t *testing.T) {
	ownerKbps := 2000
	caps := func(context.Context, *frontend.Viewer, frontend.Device, netip.Addr) (frontend.ViewerCapabilities, error) {
		return frontend.ViewerCapabilities{RemoteBitrateKbps: &ownerKbps}, nil
	}
	doc := appprefs.Default()
	doc.StreamingQualityWifi = "1080p"
	i := &instance{protocol: "jellyfin", host: frontend.Host{ViewerCapabilities: caps, AppSettings: &fakeAppSettings{doc: doc}}}
	policy := i.userDTO(httptest.NewRequest("GET", "/", nil), &frontend.Viewer{ID: 1})["Policy"].(map[string]any)
	if policy["RemoteClientBitrateLimit"] != 2_000_000 {
		t.Fatalf("RemoteClientBitrateLimit = %#v, want the owner's lower cap", policy["RemoteClientBitrateLimit"])
	}
}

func TestSavedConfigurationChangesAppSettingsOnlyWhenDifferent(t *testing.T) {
	settings := &fakeAppSettings{doc: appprefs.Default()}
	i := &instance{protocol: "emby", host: frontend.Host{AppSettings: settings}}
	v := &frontend.Viewer{ID: 1}
	// A client echoing what it was served stores nothing.
	patch, err := parseUserConfiguration(map[string]any{"EnableNextEpisodeAutoPlay": true, "IntroSkipMode": "ShowButton"})
	if err != nil {
		t.Fatal(err)
	}
	if err := i.saveAppSettings(context.Background(), v, patch); err != nil || settings.saves != 0 || settings.stored {
		t.Fatalf("echo saved: err=%v saves=%d", err, settings.saves)
	}
	patch, err = parseUserConfiguration(map[string]any{"EnableNextEpisodeAutoPlay": false, "IntroSkipMode": "None"})
	if err != nil {
		t.Fatal(err)
	}
	if err := i.saveAppSettings(context.Background(), v, patch); err != nil || settings.saves != 1 {
		t.Fatalf("change: err=%v saves=%d", err, settings.saves)
	}
	if settings.doc.AutoplayNext || settings.doc.SkipIntro != "off" {
		t.Fatalf("saved = %+v", settings.doc)
	}
	// Unknown values are ignored rather than failing the whole save.
	patch, err = parseUserConfiguration(map[string]any{"EnableNextEpisodeAutoPlay": "yes", "IntroSkipMode": "Sometimes"})
	if err != nil || patch.hasApp() {
		t.Fatalf("lenient parse: %+v %v", patch, err)
	}
}

func TestEmbyIntroSkipModeRoundTrips(t *testing.T) {
	for _, mode := range appprefs.SkipModes {
		if got := appSkipMode(embyIntroSkipMode(mode)); got != mode {
			t.Errorf("%s -> %s -> %s", mode, embyIntroSkipMode(mode), got)
		}
	}
}
