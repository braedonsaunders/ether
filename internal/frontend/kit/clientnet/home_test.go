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
	if !PlaybackLAN(ipv6, entries) || LAN(old) || LAN(ipv6) || len(ProxyPrefixes([]string{name})) != 0 {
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
	if PlaybackLAN(updated, entries) {
		t.Fatal("expired DNS answer still matched")
	}
}

func TestAwayNetworksOverrideHomeAndBuiltInRanges(t *testing.T) {
	entries := []string{"203.0.113.0/24", AwayPrefix + "192.168.1.21", AwayPrefix + "100.64.0.0/10", AwayPrefix + "203.0.113.9",
		AwayPrefix + "198.51.0.0/16", "198.51.100.0/24", AwayPrefix + "198.51.100.5", "198.51.100.5/32"}
	for ip, wantLocal := range map[string]bool{
		"192.168.1.20": true,  // built-in private range, not listed
		"192.168.1.21": false, // masquerading VPN gateway beats the built-in range
		"100.80.1.2":   false, // overlay range listed as away
		"203.0.113.8":  true,  // Home networks
		"203.0.113.9":  false, // more specific Away entry
		"198.51.7.7":   false, // Away /16
		"198.51.100.7": true,  // more specific Home /24 inside the Away /16
		"198.51.100.5": false, // equal specificity: Away wins
		"192.0.2.1":    false,
	} {
		if got := PlaybackLAN(netip.MustParseAddr(ip), entries); got != wantLocal {
			t.Errorf("PlaybackLAN(%s) = %v; want %v", ip, got, wantLocal)
		}
	}
	if got, want := LocalityReason("192.168.1.21", true, entries...), "Remote network (source 192.168.1.21, listed in Away networks)"; got != want {
		t.Errorf("LocalityReason = %q; want %q", got, want)
	}
	if got, want := LocalityReason("192.0.2.1", true, entries...), "Remote network (source 192.0.2.1)"; got != want {
		t.Errorf("LocalityReason = %q; want %q", got, want)
	}
	if !PlaybackLAN(netip.MustParseAddr("100.80.1.2"), nil) {
		t.Fatal("without away entries the overlay range should still count as home")
	}
}
