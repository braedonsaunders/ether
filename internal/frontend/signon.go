package frontend

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/browsernav"
)

// SingleSignOnLink returns the owner's single sign-on button name and the
// viewer portal address that signs a person in with the provider and then
// opens the web player open ("jellyfin" or "vela"). It is empty unless
// single sign-on is on and the portal is served over HTTPS (providers only
// return to HTTPS addresses). auto reports whether the owner turned on
// automatic sign-in.
func SingleSignOnLink(host Host, r *http.Request, open string) (name, link string, auto bool) {
	if host.SingleSignOn == nil || host.ViewerPortalURL == nil || r == nil {
		return "", "", false
	}
	name, on, auto := host.SingleSignOn()
	name = strings.TrimSpace(name)
	if !on || name == "" {
		return "", "", false
	}
	portal, err := host.ViewerPortalURL(r.Context(), r)
	if err != nil {
		return "", "", false
	}
	u, err := url.Parse(portal)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", "", false
	}
	// sso=1 asks the portal to go straight to the provider: following the
	// link is the person's choice, by click or by the automatic sign-in.
	u.RawQuery = url.Values{"open": {open}, "sso": {"1"}}.Encode()
	u.Fragment = ""
	return name, u.String(), auto
}

// AutoSignOnLink returns where a web player page load signs in by itself:
// the viewer portal's single sign-on, when the owner turned on automatic
// sign-in and r is a person opening the page in an ordinary browser (see
// browsernav.AutoSignIn). Apps that wrap a web player, TVs, desktop players
// and ?local=1 get "" and keep the player's own sign-in screen.
func AutoSignOnLink(host Host, r *http.Request, open string) string {
	if !browsernav.AutoSignIn(r) {
		return ""
	}
	_, link, auto := SingleSignOnLink(host, r, open)
	if !auto {
		return ""
	}
	return link
}
