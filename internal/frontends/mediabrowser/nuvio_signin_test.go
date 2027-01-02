package mediabrowser

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// Nuvio syncs one server token to every device on its account. Each device
// signs its requests with its own ID, so the sign-in must work on all of them
// while their playback sessions stay apart.
func TestNuvioSharesOneSignInBetweenDevices(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1, Username: "alice"}
	stored := map[string]frontend.Device{
		"nuvio": {ID: "phone", Client: "Nuvio", Product: "Nuvio"},
		"other": {ID: "phone", Client: "Findroid", Product: "Findroid"},
	}
	ident := frontendtest.GrantDeviceIdentity{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			if _, ok := stored[token]; !ok {
				return nil, frontend.ErrUnauthorized
			}
			return viewer, nil
		}},
		ResolveGrantDeviceFunc: func(_ context.Context, token, claim string) (*frontend.Viewer, frontend.Device, time.Time, error) {
			dev, ok := stored[token]
			if !ok || (claim != "" && claim != dev.ID) {
				return nil, frontend.Device{}, time.Time{}, frontend.ErrUnauthorized
			}
			return viewer, dev, time.Now().Add(time.Hour), nil
		},
	}
	var seen string
	sessions := frontendtest.Sessions{UpdateCapabilitiesFunc: func(_ context.Context, access frontend.SessionAccess, _ frontend.SessionCapabilities) error {
		seen = access.Device.ID
		return nil
	}}
	host := frontend.Host{Identity: ident, Sessions: sessions}
	jellyfin, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	emby, err := (Emby{MachineID: "test"}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	for name, handler := range map[string]http.Handler{"jellyfin": jellyfin.Handler(), "emby": emby.Handler()} {
		t.Run(name, func(t *testing.T) {
			call := func(method, path, client, device, token string) int {
				r := httptest.NewRequest(method, path, strings.NewReader("{}"))
				r.Header.Set("Content-Type", "application/json")
				if client != "" {
					r.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="%s", Device="TV", DeviceId="%s", Version="0.6.12", Token="%s"`, client, device, token))
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w.Code
			}
			for _, device := range []string{"phone", "tv", "desktop"} {
				seen = ""
				if got := call("POST", "/Sessions/Capabilities/Full", "Nuvio", device, "nuvio"); got != http.StatusNoContent {
					t.Fatalf("%s: status %d", device, got)
				}
				if seen != device {
					t.Fatalf("%s: session scoped to %q", device, seen)
				}
			}
			// A direct-play link carries the token and device but no client.
			if got := call("GET", "/Users/Me?deviceId=tv&api_key=nuvio", "", "", ""); got == http.StatusUnauthorized {
				t.Fatal("link from a second device was refused")
			}
			for _, tc := range []struct{ name, client, token string }{
				{"another app with Nuvio's token", "Findroid", "nuvio"},
				{"Nuvio with another app's token", "Nuvio", "other"},
				{"revoked token", "Nuvio", "revoked"},
			} {
				if got := call("GET", "/Users/Me", tc.client, "tv", tc.token); got != http.StatusUnauthorized {
					t.Fatalf("%s: status %d", tc.name, got)
				}
			}
		})
	}
}
