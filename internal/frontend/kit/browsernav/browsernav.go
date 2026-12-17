// Package browsernav tells a person opening a web page in a browser apart
// from an app, a TV or a script, so single sign-on can send only the person
// straight to the identity provider.
//
// The test is deliberately narrow and fails closed: anything that is not
// clearly a top-level navigation in an ordinary browser keeps the normal
// sign-in screen, where Quick Connect and passwords still work.
package browsernav

import (
	"net/http"
	"strings"
)

// LocalParam is the query parameter that always shows the local sign-in
// form. Sign-in failures and sign-out land on a URL carrying it, so a
// provider problem can never become a redirect loop.
const LocalParam = "local"

// webViewMarkers are User-Agent fragments of embedded browsers and media
// apps that load a server's web pages themselves. Compared in lower case.
var webViewMarkers = []string{
	// Android System WebView: the Jellyfin Android app and most Android
	// app shells.
	"; wv)",
	// Media apps and their desktop shells.
	"jellyfin", "emby", "moonfin", "swiftfin", "findroid", "streamyfin",
	"infuse", "kodi", "plex", "electron/", "qtwebengine",
	// TVs, TV browsers, Chromecast and Fire TV devices.
	"web0s", "webos", "tizen", "smart-tv", "smarttv", "hbbtv", "netcast",
	"crkey", "bravia", "aftb", "afts", "aftm", "aftt",
}

// AutoSignIn reports whether r is a top-level page load that a person
// started in an ordinary browser, so the page may send them on to the
// identity provider without a click.
//
// It requires the Fetch Metadata headers every current browser sends on a
// navigation (Sec-Fetch-Mode: navigate, Sec-Fetch-Dest: document). A
// request without them (an old browser, an app's HTTP client, a script)
// is not a navigation. Frames, API calls and asset loads carry other
// values and are refused too. Embedded app browsers are refused by their
// X-Requested-With header (Android WebView names the app package there)
// and by the User-Agent markers above. ?local=1 always opts out.
func AutoSignIn(r *http.Request) bool {
	if r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	h := r.Header
	if !strings.EqualFold(h.Get("Sec-Fetch-Mode"), "navigate") || !strings.EqualFold(h.Get("Sec-Fetch-Dest"), "document") {
		return false
	}
	// Android WebViews put the embedding app's package name here; scripts
	// use XMLHttpRequest. Neither is a person in a browser.
	if h.Get("X-Requested-With") != "" {
		return false
	}
	if r.URL != nil && r.URL.Query().Has(LocalParam) {
		return false
	}
	return !EmbeddedUserAgent(h.Get("User-Agent"))
}

// EmbeddedUserAgent reports whether ua belongs to an app's embedded
// browser, a media app or a TV rather than an ordinary browser. An empty
// User-Agent counts as embedded.
func EmbeddedUserAgent(ua string) bool {
	ua = strings.ToLower(strings.TrimSpace(ua))
	if ua == "" {
		return true
	}
	for _, m := range webViewMarkers {
		if strings.Contains(ua, m) {
			return true
		}
	}
	// iOS and iPadOS app web views (WKWebView) send Safari's User-Agent
	// without the "Safari/" product token that Safari, Chrome, Firefox and
	// Edge on iOS all include.
	if (strings.Contains(ua, "iphone") || strings.Contains(ua, "ipad") || strings.Contains(ua, "ipod")) &&
		strings.Contains(ua, "applewebkit") && !strings.Contains(ua, "safari/") {
		return true
	}
	return false
}
