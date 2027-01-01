package clientnet

import (
	"errors"
	"net/netip"
	"strings"
)

// Away networks are numeric only. They never enter the proxy or home DNS caches.
type awayNetwork struct {
	prefix netip.Prefix
	first  netip.Addr
	last   netip.Addr
}

func parseAwayNetwork(raw string) (awayNetwork, bool) {
	s := strings.TrimSpace(raw)
	if left, right, ok := strings.Cut(s, "-"); ok {
		return parseAwayRange(strings.TrimSpace(left), strings.TrimSpace(right))
	}
	if strings.Contains(s, "*") {
		// Only whole trailing IPv4 octets can be wildcards.
		parts := strings.Split(s, ".")
		if len(parts) != 4 {
			return awayNetwork{}, false
		}
		bits := 32
		for i := 3; i >= 0 && parts[i] == "*"; i-- {
			parts[i] = "0"
			bits -= 8
		}
		ip, err := netip.ParseAddr(strings.Join(parts, "."))
		if err != nil || !ip.Is4() || bits == 0 || bits == 32 {
			return awayNetwork{}, false
		}
		return awayNetwork{prefix: netip.PrefixFrom(ip, bits)}, true
	}
	p, err := ParseProxyEntry(s)
	return awayNetwork{prefix: p}, err == nil
}

func parseAwayRange(left, right string) (awayNetwork, bool) {
	first, err := netip.ParseAddr(left)
	if err != nil || first.Zone() != "" {
		return awayNetwork{}, false
	}
	first = first.Unmap()
	if first.Is4() && !strings.ContainsAny(right, ".:") {
		// A single final octet shares the first three octets of the start.
		start := first.String()
		right = start[:strings.LastIndexByte(start, '.')+1] + right
	}
	last, err := netip.ParseAddr(right)
	if err != nil || last.Zone() != "" {
		return awayNetwork{}, false
	}
	last = last.Unmap()
	if first.BitLen() != last.BitLen() || last.Less(first) {
		return awayNetwork{}, false
	}
	if first.IsUnspecified() && !last.Next().IsValid() {
		return awayNetwork{}, false
	}
	return awayNetwork{first: first, last: last}, true
}

// ValidateAwayEntry checks a single entry in the Away networks setting.
func ValidateAwayEntry(raw string) error {
	if _, ok := parseAwayNetwork(raw); !ok {
		return errors.New("Enter an IP address, subnet, trailing IPv4 wildcard or ordered address range.")
	}
	return nil
}

func matchesAway(ip netip.Addr, entries []string) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap().WithZone("")
	for _, raw := range entries {
		n, ok := parseAwayNetwork(raw)
		if !ok {
			continue
		}
		if n.prefix.IsValid() {
			if n.prefix.Contains(ip) {
				return true
			}
			continue
		}
		if n.first.BitLen() == ip.BitLen() && !ip.Less(n.first) && !n.last.Less(ip) {
			return true
		}
	}
	return false
}
