package safefetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"golang.org/x/net/idna"
)

type proxyDNSOriginKey struct{}
type playbackProxyDNSKey struct{}
type localPlaybackResponseKey struct{}

// LocalPlaybackResponse reports that the playback response used a direct,
// trusted route whose validated addresses were all local.
func LocalPlaybackResponse(res *http.Response) bool {
	return res != nil && res.Request != nil && res.Request.Context().Value(localPlaybackResponseKey{}) == true
}

// WithPlaybackProxyDNS lets an explicitly configured outbound proxy resolve
// an owner-approved public start, or a public playback hostname that the
// system resolver could not look up. Local answers on the latter path still
// go through validation and IP pinning.
func WithPlaybackProxyDNS(ctx context.Context, approvedStart bool) context.Context {
	return context.WithValue(ctx, playbackProxyDNSKey{}, approvedStart)
}

// WithProxyDNSOrigin grants proxy resolution at the origin of a URL issued
// by a trusted provider. It does not make that origin trusted for direct dials.
func WithProxyDNSOrigin(ctx context.Context, rawURL string) context.Context {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ctx
	}
	return context.WithValue(ctx, proxyDNSOriginKey{}, urlOrigin(u))
}

func hasProxyDNSOrigin(req *http.Request) bool {
	origin, ok := req.Context().Value(proxyDNSOriginKey{}).(requestOrigin)
	return ok && origin == urlOrigin(req.URL)
}

// ValidatePublicURLForProxy applies the same destination check as a guarded
// client with a source proxy. A subsequent fetch must still use that guard
// to re-evaluate its live route and each redirect.
func ValidatePublicURLForProxy(ctx context.Context, rawURL string, cap egress.Capability) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Hostname() == "" {
		return fmt.Errorf("%w: invalid HTTP destination", ErrBlocked)
	}
	proxy, category, err := egress.SelectGuardedProxy(req, egress.ProxyFunc(cap))
	if category != egress.CapDirect && err != nil {
		return err
	}
	if proxy != nil && category != egress.CapDirect {
		return validateProxyDestination(req.URL)
	}
	return (&Guard{}).validatePublicDestination(ctx, req.URL)
}

func privateIPLiteral(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsPrivate() && ip.Zone() == ""
}

func isLocalDNSName(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".home") || strings.HasSuffix(host, ".localdomain") ||
		host == "home.arpa" || strings.HasSuffix(host, ".home.arpa")
}

// ownerLookupLimit bounds the lookup of an owner's address before the proxy
// gets its name.
const ownerLookupLimit = 2 * time.Second

// lookupOwnerAddress resolves a host the owner entered. final reports that the
// answer stands: the proxy may not be asked by name, or the name is one only
// the owner's own network can know.
func (g *Guard) lookupOwnerAddress(ctx context.Context, host string, allowLoopback, byName bool) (ips []netip.Addr, final bool, err error) {
	final = !byName
	name := strings.TrimSuffix(strings.ToLower(host), ".")
	if _, notIP := netip.ParseAddr(name); notIP != nil {
		final = final || !strings.Contains(name, ".") || isLocalDNSName(name)
	}
	if !final {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ownerLookupLimit)
		defer cancel()
	}
	ips, err = g.resolveValidatedIPs(ctx, host, true, allowLoopback)
	var refused *BlockedAddressError
	if !final && (slices.ContainsFunc(ips, sinkholeIP) || errors.As(err, &refused) && sinkholeIP(refused.Addr)) {
		return nil, false, fmt.Errorf("%s is blocked by the local DNS", host)
	}
	return ips, final, err
}

// sinkholeIP reports what a DNS blocker answers for a name it hides.
func sinkholeIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsUnspecified() || ip.IsLoopback()
}

func publicOnly(ips []netip.Addr) []netip.Addr {
	var public []netip.Addr
	for _, ip := range ips {
		if IsPublicIP(ip) {
			public = append(public, ip)
		}
	}
	return public
}

func validateProxyDestination(u *url.URL) error {
	host := u.Hostname()
	if ip, err := netip.ParseAddr(strings.TrimSuffix(host, ".")); err == nil {
		if ip.Zone() == "" && IsPublicIP(ip) {
			return nil
		}
		return &BlockedAddressError{Host: host, Addr: ip}
	}
	ascii, err := idna.Lookup.ToASCII(host)
	ascii = strings.TrimSuffix(strings.ToLower(ascii), ".")
	if err == nil && strings.Contains(ascii, ".") && validDNSName(ascii) && !isLocalDNSName(ascii) {
		// Prevent alternate IP spellings such as abbreviated IPv4.
		tld := ascii[strings.LastIndexByte(ascii, '.')+1:]
		if tld != "" && tld[0] >= 'a' && tld[0] <= 'z' {
			return nil
		}
	}
	return fmt.Errorf("%w: invalid proxy destination host %q", ErrBlocked, host)
}

func (p policyTransport) roundTripWithProxyDNS(req *http.Request, proxy *url.URL, category egress.Capability) (*http.Response, error) {
	if err := validateProxyDestination(req.URL); err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	dec := &routeDecision{trusted: p.trusted, proxy: proxy, host: req.URL.Hostname(), port: urlDefaultPort(req.URL)}
	bound := req.Clone(context.WithValue(req.Context(), routeDecisionKey{}, dec))
	// net/http uses Request.Host for the HTTP proxy request URI. Bind that
	// field to the same hostname checked above so it cannot select a second
	// destination. HTTPS uses the original URL for CONNECT and TLS.
	if proxy.Scheme == "http" || proxy.Scheme == "https" {
		if req.URL.Scheme == "http" {
			bound.Host = bound.URL.Host
		}
	}
	egress.LogProxyDNS(category, req.URL.Hostname())
	resp, err := p.proxied.RoundTrip(bound)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}
