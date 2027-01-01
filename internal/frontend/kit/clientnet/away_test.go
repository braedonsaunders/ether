package clientnet

import (
	"net/netip"
	"testing"
)

func TestAwayNetworks(t *testing.T) {
	for _, tc := range []struct{ entry, inside, outside string }{
		{"192.168.178.201", "::ffff:192.168.178.201", "192.168.178.200"},
		{"::ffff:192.168.178.201/128", "192.168.178.201", "192.168.178.202"},
		{"192.168.178.*", "192.168.178.255", "192.168.179.0"},
		{"192.168.*.*", "192.168.178.0", "192.169.0.0"},
		{"10.*.*.*", "10.0.0.1", "11.0.0.1"},
		{"192.168.178.0/24", "192.168.178.1", "192.168.177.255"},
		{" 192.168.178.201 - 254 ", "192.168.178.254", "192.168.178.255"},
		{"192.168.178.201-192.168.179.10", "192.168.179.0", "192.168.179.11"},
		{"fd00::201", "fd00::201", "fd00::202"},
		{"fd00:1234::/64", "fd00:1234::42", "fd00:1234:0:1::1"},
		{"fd00::200-fd00::254", "fd00::254", "fd00::255"},
	} {
		entries := []string{tc.entry}
		if err := ValidateAwayEntry(tc.entry); err != nil {
			t.Errorf("%s: %v", tc.entry, err)
		}
		if !matchesAway(netip.MustParseAddr(tc.inside), entries) || matchesAway(netip.MustParseAddr(tc.outside), entries) {
			t.Errorf("unexpected membership for %+v", tc)
		}
	}

	for _, bad := range []string{
		"", "*", "*.*.*.*", "0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96", "0.0.0.0-255.255.255.255",
		"::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "10.*.1.*", "10.*", "10.1.1.1*", "10.0.0.1/33",
		"192.168.178.250-200", "192.168.178.1-256", "fd00::1-2", "fd00::1-10.0.0.1", "fe80::1%eth0",
		"home.example.com", "https://192.168.178.1", "192.168.178.1:8080",
	} {
		if ValidateAwayEntry(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestAwayOverridesHomeOnlyForPlayback(t *testing.T) {
	home := []string{"192.168.178.0/24", "203.0.113.8"}
	away := []string{"203.0.113.8", "192.168.178.201-192.168.178.254"}
	for _, raw := range []string{"192.168.178.201", "192.168.178.225", "192.168.178.254", "203.0.113.8"} {
		ip := netip.MustParseAddr(raw)
		if !PlaybackLAN(ip, home, nil) || PlaybackLAN(ip, home, away) {
			t.Errorf("expected away override for %s", raw)
		}
	}
	for _, raw := range []string{"192.168.178.42", "192.168.178.200", "192.168.179.201", "127.0.0.1"} {
		if !PlaybackLAN(netip.MustParseAddr(raw), home, away) {
			t.Errorf("unexpected override for %s", raw)
		}
	}
	if !LAN(netip.MustParseAddr("192.168.178.201")) || LAN(netip.MustParseAddr("203.0.113.8")) {
		t.Fatal("playback settings affected LAN classification")
	}
}
