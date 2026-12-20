package clientnet

import (
	"net/netip"
	"testing"
	"time"
)

func TestHomeEntryValidation(t *testing.T) {
	for raw, want := range map[string]string{
		"http://192.168.7.129:3400/": "192.168.7.129",
		"https://home.example.com":   "home.example.com",
		"http://[2001:db8::1]:3400/": "2001:db8::1",
	} {
		if got, err := NormalizeHomeEntry(raw); err != nil || got != want {
			t.Errorf("NormalizeHomeEntry(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	if !PlaybackLAN(netip.MustParseAddr("192.168.7.129"), nil) {
		t.Fatal("private addresses should count as home without any entries")
	}
	for _, valid := range []string{"203.0.113.8", "2001:db8:1200::/56", "Home.Example.com.", " ::ffff:203.0.113.8/128 "} {
		if err := ValidateHomeEntry(valid); err != nil {
			t.Errorf("%q: %v", valid, err)
		}
	}
	for _, invalid := range []string{"0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96", "proxy", "foo.-test.net", "ftp://home.example.com", "home.example.com:123"} {
		if ValidateHomeEntry(invalid) == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func TestHomeDNSRefreshDoesNotGrantProxyTrust(t *testing.T) {
	const name = "home.example.com."
	old := netip.MustParseAddr("203.0.113.8")
	updated := netip.MustParseAddr("198.51.100.19")
	ipv6 := netip.MustParseAddr("2001:db8:1200::42")
	table := map[string][]netip.Addr{name: {old, ipv6}}
	mu := fakeProxyDNS(t, table)
	homeHosts.mu.Lock()
	homeHosts.entries = nil
	homeHosts.mu.Unlock()
	entries := []string{"Home.Example.com"}
	if reason := LocalityReason(old.String(), false, entries...); reason != "Home network (source 203.0.113.8, listed in Home networks)" {
		t.Fatalf("home reason = %q", reason)
	}
	if !PlaybackLAN(ipv6, entries) || !PlaybackOnSubnet(ipv6, entries) || LAN(old) || LAN(ipv6) || len(ProxyPrefixes([]string{name})) != 0 {
		t.Fatal("public DNS answers must apply only to playback")
	}

	refresh := func(stale bool) {
		t.Helper()
		homeHosts.mu.Lock()
		entry := homeHosts.entries[name]
		entry.expires = time.Now().Add(-time.Second)
		if !stale {
			entry.staleUntil = time.Time{}
		}
		homeHosts.mu.Unlock()
		homeHosts.start(name, true)
		homeHosts.mu.Lock()
		ready := entry.ready
		homeHosts.mu.Unlock()
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Fatal("DNS refresh did not complete")
		}
	}

	mu.Lock()
	table[name] = []netip.Addr{updated}
	mu.Unlock()
	refresh(true)
	if PlaybackLAN(old, entries) || PlaybackLAN(ipv6, entries) || !PlaybackLAN(updated, entries) {
		t.Fatal("refresh did not replace both previous addresses")
	}
	mu.Lock()
	delete(table, name)
	mu.Unlock()
	refresh(false)
	if PlaybackLAN(updated, entries) || PlaybackOnSubnet(updated, entries) {
		t.Fatal("expired DNS answer still matched")
	}
}

func TestPlaybackOnSubnetUsesAttachedAndConfiguredNetworks(t *testing.T) {
	t.Cleanup(OverrideHostPrefixes([]netip.Prefix{
		netip.MustParsePrefix("192.168.3.0/24"),
		netip.MustParsePrefix("172.18.0.0/16"), // attached container bridge
		netip.MustParsePrefix("2001:db8:abcd:1::/64"),
	}))
	home := []string{"10.40.5.0/24", "100.64.11.21", "fd02::/64"}
	for _, tc := range []struct {
		source string
		local  bool
	}{
		{"192.168.3.10", true},
		{"::ffff:192.168.3.10", true},
		{"192.168.4.10", false},
		{"172.18.0.2", true},
		{"172.19.0.2", false},
		{"10.40.5.12", true},
		{"10.40.6.12", false},
		{"100.64.11.21", true},
		{"100.64.11.22", false},
		{"fd02::12", true},
		{"fd03::12", false},
		{"2001:db8:abcd:1::42", true},
		{"2001:db8:abcd:2::42", false},
		{"127.0.0.1", true},
		{"::1", true},
		{"fe80::1%en0", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"", false},
	} {
		ip, _ := netip.ParseAddr(tc.source)
		if got := PlaybackOnSubnet(ip, home); got != tc.local {
			t.Errorf("PlaybackOnSubnet(%q) = %v, want %v", tc.source, got, tc.local)
		}
	}
}
