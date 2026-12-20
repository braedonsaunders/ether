package debrid

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Debridge has no fixed endpoint: its address is configured by the owner
// or operator. Only these fixed HTTPS endpoints use the API transport
// without the destination guard.
var builtInAPIHosts = map[string]string{
	"premiumize": "www.premiumize.me",
	"realdebrid": "api.real-debrid.com",
	"alldebrid":  "api.alldebrid.com",
	"torbox":     "api.torbox.app",
	"debridlink": "debrid-link.com",
	"offcloud":   "offcloud.com",
	"torrin":     "api.torrin.app",
}

func newProviderAPIClient(base string, timeout time.Duration) *http.Client {
	client := newDebridClient(timeout)
	host := fixedAPIHost(base)
	for _, allowed := range builtInAPIHosts {
		if host == allowed {
			return client
		}
	}
	return (&safefetch.Guard{}).Client(client)
}

func fixedAPIHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// providerIssuedURL is called only with a URL returned by Acquire or Link.
// Plugin providers, replacements with an injected HTTP client, and arbitrary
// payload URLs cannot grant proxy DNS access to a media origin.
func providerIssuedURL(provider Provider, rawURL string) string {
	var opts ProviderOptions
	switch p := provider.(type) {
	case *premiumize:
		opts = p.opts
	case *realDebrid:
		opts = p.opts
	case *allDebrid:
		opts = p.opts
	case *torBox:
		opts = p.opts
	case *debridLink:
		opts = p.opts
	case *offcloud:
		opts = p.opts
	case *torrin:
		opts = p.opts
	case *debridge:
		opts = p.opts
	default:
		return ""
	}
	if opts.customAPIClient {
		return ""
	}
	base, err := url.Parse(opts.BaseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil {
		return ""
	}
	kind := provider.Kind()
	if kind == "debridge" || fixedAPIHost(opts.BaseURL) == builtInAPIHosts[kind] {
		return rawURL
	}
	return ""
}

func withProviderProxyDNS(ctx context.Context, approved, target string) context.Context {
	if approved == target {
		return safefetch.WithProxyDNSOrigin(ctx, approved)
	}
	return ctx
}

func providerLinkMAC(key []byte, p Payload) []byte {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%q %q %q", p.Provider, p.Kind, p.URL)
	return mac.Sum(nil)
}

func (s *Service) attestProviderLink(provider Provider, p *Payload) {
	p.ProviderLinkProof = ""
	if len(s.opts.ProviderLinkKey) != 0 && providerIssuedURL(provider, p.URL) != "" {
		p.ProviderLinkProof = hex.EncodeToString(providerLinkMAC(s.opts.ProviderLinkKey, *p))
	}
}

func (s *Service) hasProviderLinkProof(p Payload) bool {
	if s == nil || len(s.opts.ProviderLinkKey) == 0 || p.ProviderLinkProof == "" {
		return false
	}
	proof, err := hex.DecodeString(p.ProviderLinkProof)
	return err == nil && hmac.Equal(proof, providerLinkMAC(s.opts.ProviderLinkKey, p))
}

func (s *Service) withProviderLinkDNS(ctx context.Context, p Payload, target string) context.Context {
	if p.URL == target && s.hasProviderLinkProof(p) {
		return safefetch.WithProxyDNSOrigin(ctx, target)
	}
	return ctx
}

// replayProviderLink is called after the provider approves the new CDN edge.
// A legacy or unverified link cannot grant proxy DNS access to another host.
func (s *Service) replayProviderLink(p Payload, target string) Payload {
	verified := s.hasProviderLinkProof(p)
	p.URL, p.ProviderLinkProof, p.OnReplayEdge = target, "", true
	if verified {
		p.ProviderLinkProof = hex.EncodeToString(providerLinkMAC(s.opts.ProviderLinkKey, p))
	}
	return p
}
