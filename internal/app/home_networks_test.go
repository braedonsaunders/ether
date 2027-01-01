package app

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func TestHomeNetworksSaveAffectsPlaybackAndKeepsConsoleRestricted(t *testing.T) {
	a := setupTestAppOwner(t)
	ip := netip.MustParseAddr("203.0.113.8")
	if a.playbackLAN(ip) {
		t.Fatal("public source was local before configuring the setting")
	}
	const path = "/api/config/server"
	bad := doAdminAPI(t, a, http.MethodPut, path, `{"homeNetworks":["::/0"]}`)
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "server.homeNetworks") {
		t.Fatalf("wildcard save = %d: %s", bad.Code, bad.Body.String())
	}
	saved := doAdminAPI(t, a, http.MethodPut, path, `{"homeNetworks":["203.0.113.8","2001:db8:1200::/56"]}`)
	if saved.Code != http.StatusOK || !a.playbackLAN(ip) {
		t.Fatalf("save = %d: %s, playback local = %v", saved.Code, saved.Body.String(), a.playbackLAN(ip))
	}
	if got := a.playbackLocalityReason(ip.String(), false); got != "Home network (source 203.0.113.8, listed in Home networks)" {
		t.Fatalf("network reason = %q", got)
	}
	req := httptest.NewRequest(http.MethodGet, "/ether/api/config", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Forwarded-For", ip.String())
	req.Header.Set("X-Plex-Token", "test-owner")
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("console exposed to a configured home network: %d", w.Code)
	}
	cleared := doAdminAPI(t, a, http.MethodPut, path, `{"homeNetworks":[]}`)
	if cleared.Code != http.StatusOK || a.playbackLAN(ip) {
		t.Fatalf("clear = %d: %s, playback local = %v", cleared.Code, cleared.Body.String(), a.playbackLAN(ip))
	}
}

func TestAwayNetworksSaveAppliesToPlaybackRules(t *testing.T) {
	a := setupTestAppOwner(t)
	const path = "/api/config/server"
	ip := netip.MustParseAddr("192.168.178.201")
	saved := doAdminAPI(t, a, http.MethodPut, path, `{"awayNetworks":["192.168.178.201-254"]}`)
	if saved.Code != http.StatusOK || a.playbackLAN(ip) {
		t.Fatalf("save = %d: %s, playback local = %v", saved.Code, saved.Body.String(), a.playbackLAN(ip))
	}
	if got := a.playbackLocalityReason(ip.String(), true); got != "Remote network (source 192.168.178.201, listed in Away networks)" {
		t.Fatalf("network reason = %q", got)
	}
	bad := doAdminAPI(t, a, http.MethodPut, path, `{"awayNetworks":["192.168.178.254-201"]}`)
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "server.awayNetworks") || a.playbackLAN(ip) {
		t.Fatalf("invalid edit = %d: %s", bad.Code, bad.Body.String())
	}

	q := config.Quality{Rules: []config.QualityRule{{ID: "vpn", Where: config.WhereAway, MaxBitrateKbps: 20000}}}
	decision := func() resolver.QualityAnswer {
		return resolver.ExplainQuality(resolver.QualityQuestion{
			Quality:        q,
			Caps:           core.ClientCaps{Remote: !a.playbackLAN(ip)},
			RemoteDisabled: true,
		})
	}
	if got := decision(); !got.Blocked || got.BitrateKbps != 20000 {
		t.Fatalf("away playback = %+v", got)
	}
	cleared := doAdminAPI(t, a, http.MethodPut, path, `{"awayNetworks":[]}`)
	if got := decision(); cleared.Code != http.StatusOK || got.Blocked || got.BitrateKbps != 0 || !a.playbackLAN(ip) {
		t.Fatalf("clear = %d: %s, playback = %+v", cleared.Code, cleared.Body.String(), got)
	}
}
