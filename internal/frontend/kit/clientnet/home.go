package clientnet

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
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

// AwayPrefix marks a playback entry as an away network (see
// config.Server.PlaybackNetworks), e.g. a VPN gateway that masquerades
// remote clients behind a LAN address.
const AwayPrefix = "!"

// ClassifyHome adds configured networks to the playback locality decision.
// Like a routing table, the most specific configured Home or Away entry
// decides (Away on a tie); with no match the built-in ranges apply.
func ClassifyHome(ip netip.Addr, entries []string) Locality {
	result := Classify(ip)
	if !result.IP.IsValid() || result.IP.IsUnspecified() || result.IP.IsMulticast() {
		return result
	}
	var home, away []string
	for _, e := range entries {
		if a, ok := strings.CutPrefix(e, AwayPrefix); ok {
			away = append(away, a)
		} else {
			home = append(home, e)
		}
	}
	best, local := -1, false
	for _, list := range []struct {
		entries []string
		local   bool
	}{{away, false}, {home, true}} {
		for _, prefix := range HomePrefixes(list.entries) {
			if prefix.Contains(result.IP) && prefix.Bits() > best {
				best, local = prefix.Bits(), list.local
			}
		}
	}
	switch {
	case best < 0:
		return result
	case local:
		return Locality{Local: true, IP: result.IP, Reason: fmt.Sprintf("Home network (source %s, listed in Home networks)", result.IP)}
	default:
		return Locality{IP: result.IP, Reason: fmt.Sprintf("Remote network (source %s, listed in Away networks)", result.IP)}
	}
}

// PlaybackLAN classifies a verified source for playback quality and policy.
func PlaybackLAN(ip netip.Addr, entries []string) bool {
	return ClassifyHome(ip, entries).Local
}
