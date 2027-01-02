package debrid

import (
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
)

// MediaRelayReason says why this file is not handed to a player.
func (s *httpSource) MediaRelayReason() string {
	s.f.mu.Lock()
	p := s.f.pl
	s.f.mu.Unlock()
	switch p.Kind {
	case config.DebridTorBox:
		if s.f.e.svc.linkCarriesCredential(p) {
			return "This TorBox link contains the account's key, so it plays through Ether."
		}
	case config.DebridRealDebrid, config.DebridAllDebrid, config.DebridPremiumize:
		if s.f.e.svc.linkCarriesCredential(p) {
			label, _ := kindLabel(p.Kind)
			return "This " + label + " link carries a key or token, so it plays through Ether."
		}
	case config.DebridDebrider:
		return "Debrider's download link carries the account's API key"
	case config.DebridOffcloud:
		return "Offcloud's download link also opens the other files of the download"
	case config.DebridDebridLink, config.DebridTorrin, config.DebridEasyDebrid:
		label, _ := kindLabel(p.Kind)
		return "Ether cannot tell that " + label + "'s download link opens only this file"
	}
	return ""
}

// credentialParameters are the parameter names a link uses for a token or key.
var credentialParameters = []string{"token", "access_token", "auth", "key", "apikey", "api_key", "password", "pass", "pin", "customer_id"}

// linkCarriesCredential reports a link that may open more than this one file:
// it names a user before the host, has a parameter named like a token or key,
// whatever its value, or holds the account's own key anywhere. A link Ether
// cannot judge counts as one that does. TorBoxTokenHost marks a link whose
// token Ether took out and puts back on its own requests.
func (s *Service) linkCarriesCredential(p Payload) bool {
	if p.TorBoxTokenHost != "" {
		return true
	}
	u, err := url.Parse(p.URL)
	if err != nil || u.User != nil {
		return true
	}
	for _, field := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		name, _, _ := strings.Cut(field, "=")
		name, err := url.QueryUnescape(name)
		if err != nil || slices.Contains(credentialParameters, strings.ToLower(name)) {
			return true
		}
	}
	for _, account := range s.Config().Providers {
		if account.ID == p.Provider {
			return providerCredentialEcho(account.APIKey, p.URL)
		}
	}
	return true
}

// DirectURL implements core.DirectURLSource. The link is the file's current
// route and must still be fresh by the engine's own margin: an expired
// signature is worse for a client than a relayed read, because a player has no
// way to ask Ether for a new one.
func (s *httpSource) DirectURL() (core.DirectSourceLink, bool) {
	f := s.f
	f.mu.Lock()
	p, unavailable := f.pl, f.closed || f.expiredGen == f.gen
	f.mu.Unlock()
	if unavailable || !f.e.svc.directKind(p) || (!p.IsDirect() && p.Provider == "") || p.OnReplayEdge || p.Zip != nil || !f.e.svc.fresh(p) {
		return core.DirectSourceLink{}, false
	}
	if p.directUnresolved || p.DirectRedirectUnsafe || !f.e.svc.safeProviderPayloadLinks(p) {
		return core.DirectSourceLink{}, false
	}
	dest, err := url.Parse(p.URL)
	if err != nil || dest.Scheme != "https" || dest.Host == "" || dest.User != nil {
		return core.DirectSourceLink{}, false
	}
	if p.IsDirect() {
		if !strings.HasPrefix(p.Link, "https://") || dest.ForceQuery || dest.RawQuery != "" || dest.Fragment != "" || strings.Contains(p.URL, "#") {
			return core.DirectSourceLink{}, false
		}
		initial, err := url.Parse(p.Link)
		if err != nil || initial.Host == "" {
			return core.DirectSourceLink{}, false
		}
		if proxy, _, err := egress.Current().Connection(egress.CapStremio, initial, false); err != nil || proxy != "" {
			return core.DirectSourceLink{}, false
		}
	}
	cached := f.nblocks > 0 && f.present(0)
	kind := p.Kind
	if p.IsDirect() {
		kind = ""
	}
	return core.DirectSourceLink{URL: p.URL, Provider: payloadOrigin(p), DebridKind: kind, Edge: dest.Hostname(),
		Expires: p.Expires, Addon: p.IsDirect(), CachedHead: cached}, true
}

// directKind reports whether the provider vouches that a player can fetch the
// link unaided.
func (s *Service) directKind(p Payload) bool {
	switch p.Kind {
	case KindHTTP:
		return p.PlainAddonStream && !p.MediaLink && !p.PluginStream && p.StreamProvider == "" && len(p.Headers) == 0
	case config.DebridDebridge:
		return p.Redirectable
	}
	return slices.Contains(config.DebridDirectLinkKinds, p.Kind) && !s.linkCarriesCredential(p)
}
