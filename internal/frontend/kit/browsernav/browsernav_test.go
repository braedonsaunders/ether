package browsernav

import (
	"net/http/httptest"
	"testing"
)

const (
	desktopChrome  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"
	desktopFirefox = "Mozilla/5.0 (X11; Linux x86_64; rv:143.0) Gecko/20100101 Firefox/143.0"
	iosSafari      = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Mobile/15E148 Safari/604.1"
	iosChrome      = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/141.0.0.0 Mobile/15E148 Safari/604.1"
	iosWebView     = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148"
	androidChrome  = "Mozilla/5.0 (Linux; Android 15; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Mobile Safari/537.36"
	androidWebView = "Mozilla/5.0 (Linux; Android 15; Pixel 8; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/141.0.0.0 Mobile Safari/537.36"
	jellyfinPlayer = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) JellyfinMediaPlayer 1.12.0 Chrome/122.0.0.0 Safari/537.36"
	lgTV           = "Mozilla/5.0 (Web0S; Linux/SmartTV) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/94.0.4606.128 Safari/537.36 WebAppManager"
	samsungTV      = "Mozilla/5.0 (SMART-TV; LINUX; Tizen 7.0) AppleWebKit/537.36 (KHTML, like Gecko) 94.0.4606.31/7.0 TV Safari/537.36"
	electronShell  = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Vela/1.0 Chrome/138.0.0.0 Electron/37.2.0 Safari/537.36"
	swiftfin       = "Swiftfin/1.3 (iOS 18.5)"
	findroid       = "okhttp/4.12.0"
)

func request(method, target, ua string, headers map[string]string) bool {
	r := httptest.NewRequest(method, target, nil)
	if ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return AutoSignIn(r)
}

var navigate = map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Fetch-Site": "none", "Sec-Fetch-User": "?1"}

func with(extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range navigate {
		out[k] = v
	}
	for k, v := range extra {
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

func TestAutoSignInOnlyForBrowserNavigations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		method  string
		target  string
		ua      string
		headers map[string]string
		want    bool
	}{
		{"desktop Chrome page load", "GET", "/ether/", desktopChrome, navigate, true},
		{"desktop Firefox page load", "GET", "/ether/me", desktopFirefox, navigate, true},
		{"iOS Safari", "GET", "/web/", iosSafari, navigate, true},
		{"iOS Chrome", "GET", "/web/", iosChrome, navigate, true},
		{"Android Chrome", "GET", "/vela/", androidChrome, navigate, true},
		{"reload without user activation", "GET", "/ether/", desktopChrome, with(map[string]string{"Sec-Fetch-User": ""}), true},

		{"escape hatch", "GET", "/ether/?local=1", desktopChrome, navigate, false},
		{"escape hatch without value", "GET", "/ether/me?local", desktopChrome, navigate, false},
		{"API fetch", "GET", "/ether/api/bootstrap", desktopChrome, with(map[string]string{"Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}), false},
		{"same-origin fetch", "GET", "/ether/", desktopChrome, with(map[string]string{"Sec-Fetch-Mode": "same-origin", "Sec-Fetch-Dest": "empty"}), false},
		{"iframe", "GET", "/web/", desktopChrome, with(map[string]string{"Sec-Fetch-Dest": "iframe"}), false},
		{"script asset", "GET", "/web/main.js", desktopChrome, with(map[string]string{"Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "script"}), false},
		{"POST navigation", "POST", "/ether/", desktopChrome, navigate, false},
		{"no fetch metadata (old browser or HTTP client)", "GET", "/ether/", desktopChrome, nil, false},
		{"XMLHttpRequest", "GET", "/ether/", desktopChrome, with(map[string]string{"X-Requested-With": "XMLHttpRequest"}), false},

		{"Jellyfin Android app WebView (package header)", "GET", "/web/", androidChrome, with(map[string]string{"X-Requested-With": "org.jellyfin.mobile"}), false},
		{"Android WebView without the header", "GET", "/web/", androidWebView, navigate, false},
		{"iOS app WebView", "GET", "/web/", iosWebView, navigate, false},
		{"Jellyfin Media Player", "GET", "/web/index.html", jellyfinPlayer, navigate, false},
		{"LG TV", "GET", "/web/", lgTV, navigate, false},
		{"Samsung TV", "GET", "/web/", samsungTV, navigate, false},
		{"Electron shell", "GET", "/vela/", electronShell, navigate, false},
		{"Swiftfin", "GET", "/web/", swiftfin, navigate, false},
		{"Findroid HTTP client", "GET", "/web/", findroid, nil, false},
		{"no User-Agent", "GET", "/ether/", "", navigate, false},
	} {
		if got := request(tc.method, tc.target, tc.ua, tc.headers); got != tc.want {
			t.Errorf("%s: AutoSignIn = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAutoSignInNil(t *testing.T) {
	if AutoSignIn(nil) {
		t.Fatal("nil request is not a navigation")
	}
}
