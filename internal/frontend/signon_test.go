package frontend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func signOnHost(portal string, on, auto bool) Host {
	return Host{
		ViewerPortalURL: func(context.Context, *http.Request) (string, error) { return portal, nil },
		SingleSignOn: func(context.Context) (SignOnProvider, bool) {
			return SignOnProvider{ID: "ether.oidc", Name: "Pocket ID", Auto: auto}, on
		},
	}
}

func browserNavigation(target string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	r.Header.Set("Sec-Fetch-Dest", "document")
	r.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15")
	return r
}

func TestSingleSignOnLink(t *testing.T) {
	r := browserNavigation("/web/")
	name, link, auto := SingleSignOnLink(signOnHost("https://ether.example.com/ether/me?x=1#frag", true, true), r, "jellyfin")
	if name != "Pocket ID" || link != "https://ether.example.com/ether/me?open=jellyfin&sso=ether.oidc" || !auto {
		t.Fatalf("got %q %q %v", name, link, auto)
	}
	for label, host := range map[string]Host{
		"off":        signOnHost("https://ether.example.com/ether/me", false, true),
		"plain HTTP": signOnHost("http://ether.example.com/ether/me", true, true),
		"userinfo":   signOnHost("https://user@ether.example.com/ether/me", true, true),
		"no portal": {SingleSignOn: func(context.Context) (SignOnProvider, bool) {
			return SignOnProvider{ID: "ether.oidc", Name: "Pocket ID"}, true
		}},
	} {
		if _, link, _ := SingleSignOnLink(host, r, "jellyfin"); link != "" {
			t.Errorf("%s: offered %q", label, link)
		}
	}
}

func TestAutoSignOnLinkOnlyForBrowserNavigations(t *testing.T) {
	host := signOnHost("https://ether.example.com/ether/me", true, true)
	if got := AutoSignOnLink(host, browserNavigation("/vela/"), "vela"); got != "https://ether.example.com/ether/me?open=vela&sso=ether.oidc" {
		t.Fatalf("browser: %q", got)
	}
	if got := AutoSignOnLink(signOnHost("https://ether.example.com/ether/me", true, false), browserNavigation("/vela/"), "vela"); got != "" {
		t.Fatalf("automatic sign-in off: %q", got)
	}
	app := browserNavigation("/web/")
	app.Header.Set("X-Requested-With", "org.jellyfin.mobile")
	if got := AutoSignOnLink(host, app, "jellyfin"); got != "" {
		t.Fatalf("app web view: %q", got)
	}
	if got := AutoSignOnLink(host, browserNavigation("/web/?local=1"), "jellyfin"); got != "" {
		t.Fatalf("?local=1: %q", got)
	}
}
