package clientnet

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// InvalidHomeEntry explains the formats accepted by the Home networks field.
const InvalidHomeEntry = "Enter a specific address, such as 192.168.7.129, 192.168.7.0/24, or home.example.com."

// NormalizeHomeEntry accepts an IP, a specific subnet, a dotted host name,
// or a pasted HTTP(S) address. A URL adds only that host, never a subnet.
func NormalizeHomeEntry(raw string) (string, error) {
	entry := strings.TrimSpace(raw)
	if strings.Contains(entry, "://") {
		address, err := ParsePublishedAddress(entry)
		if err != nil {
			return "", errors.New(InvalidHomeEntry)
		}
		entry = address.Host
	}
	if _, err := ParseProxyEntry(entry); err == nil {
		return entry, nil
	}
	if _, ok := homeHostName(entry); ok {
		return entry, nil
	}
	return "", errors.New(InvalidHomeEntry)
}

// ValidateHomeEntry checks that an entry can be used for playback locality.
func ValidateHomeEntry(raw string) error {
	_, err := NormalizeHomeEntry(raw)
	return err
}

func homeHostName(raw string) (string, bool) {
	name, ok := proxyHostName(raw)
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	if !ok || len(labels) < 2 {
		return "", false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || strings.Contains(label, "_") {
			return "", false
		}
	}
	// Anchor the name so resolver search domains cannot change its meaning.
	return strings.TrimSuffix(name, ".") + ".", true
}

// HomePrefixes resolves owner-configured playback networks. DNS can contribute
// public answers, and uses a cache independent of reverse-proxy trust.
func HomePrefixes(entries []string) []netip.Prefix {
	return homeHosts.prefixes(entries, true)
}

// ClassifyHome adds configured networks to the playback locality decision.
func ClassifyHome(ip netip.Addr, entries []string) Locality {
	result := Classify(ip)
	if result.Local || !result.IP.IsValid() || result.IP.IsUnspecified() || result.IP.IsMulticast() {
		return result
	}
	for _, prefix := range HomePrefixes(entries) {
		if prefix.Contains(result.IP) {
			result.Local = true
			result.Reason = fmt.Sprintf("Home network (source %s, listed in Home networks)", result.IP)
			return result
		}
	}
	return result
}

// PlaybackLAN classifies a verified source for playback quality and policy.
func PlaybackLAN(ip netip.Addr, entries []string) bool {
	return ClassifyHome(ip, entries).Local
}

// PlaybackOnSubnet reports whether the resolved source is on an attached
// subnet or an explicitly configured Home network. Configured names use the
// existing background cache and never trigger a lookup here.
func PlaybackOnSubnet(ip netip.Addr, entries []string) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	for _, p := range cachedInterfacePrefixes().playback {
		if p.Contains(ip) {
			return true
		}
	}
	for _, raw := range entries {
		if p, err := ParseProxyEntry(raw); err == nil {
			if p.Contains(ip) {
				return true
			}
		} else if name, ok := homeHostName(raw); ok && cachedHomeContains(name, ip) {
			return true
		}
	}
	return false
}

func cachedHomeContains(name string, ip netip.Addr) bool {
	homeHosts.mu.Lock()
	defer homeHosts.mu.Unlock()
	entry := homeHosts.entries[name]
	if entry == nil || !time.Now().Before(entry.staleUntil) {
		return false
	}
	for _, p := range entry.prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
