package safefetch

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/egress"
)

// OwnerClient returns a copy of base for a service whose address the owner
// entered (WithTrustedOrigin). With an outbound proxy on, that address takes the
// route the guard gives it: direct when it is in the owner's own network. Any other
// request, and every request without such a proxy, goes the way base sends it.
func (g *Guard) OwnerClient(base *http.Client) *http.Client {
	c := *base
	ht, ok := c.Transport.(*http.Transport)
	if !ok {
		return &c
	}
	if g == nil {
		g = &Guard{}
	}
	c.Transport = ownerRoute{base: ht, owner: g.policyTransport(ht, true)}
	return &c
}

type ownerRoute struct {
	base  *http.Transport
	owner http.RoundTripper
}

func (t ownerRoute) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base.Proxy == nil || !isTrustedRequest(req) {
		return t.base.RoundTrip(req)
	}
	if _, category, _ := egress.SelectGuardedProxy(req, t.base.Proxy); category == egress.CapDirect {
		return t.base.RoundTrip(req)
	}
	return t.owner.RoundTrip(req)
}

func (t ownerRoute) CloseIdleConnections() {
	t.base.CloseIdleConnections()
	if c, ok := t.owner.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}
