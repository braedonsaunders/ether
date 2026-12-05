package safefetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func indexerTransportTestBody(t *testing.T, client *http.Client, req *http.Request) string {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestIndexerTransportReceivesValidatedRoute(t *testing.T) {
	const origin = "http://indexer.test:8080"
	const target = origin + "/a%20b?x=1"
	proxyURL, err := url.Parse("http://proxy.test:8888")
	if err != nil {
		t.Fatal(err)
	}
	var lookedUp, selected, handedOff, proxyDials int
	proxyDialResult := errors.New("test dial result")
	const headerTimeout = 2 * time.Second
	const headerLimit = 8192
	base := &http.Transport{
		ResponseHeaderTimeout:  headerTimeout,
		MaxResponseHeaderBytes: headerLimit,
		Proxy: func(r *http.Request) (*url.URL, error) {
			selected++
			if lookedUp != 1 || r.URL.String() != target {
				t.Errorf("proxy selector saw %s after %d lookups", r.URL, lookedUp)
			}
			if selected != 1 {
				return nil, errors.New("proxy was selected twice")
			}
			return proxyURL, nil
		},
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			proxyDials++
			if network != "tcp" || addr != proxyURL.Host {
				t.Errorf("proxy dial got %s %s, want tcp %s", network, addr, proxyURL.Host)
			}
			return nil, proxyDialResult
		},
	}
	guard := &Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			lookedUp++
			if host != "indexer.test" {
				t.Errorf("lookup got %q, want indexer.test", host)
			}
			return []netip.Addr{netip.MustParseAddr("::ffff:192.0.2.10"), netip.MustParseAddr("2001:db8::11")}, nil
		},
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("unexpected native dial to %s", addr)
		},
		IndexerTransport: func(r *http.Request, route IndexerRoute) (*http.Response, error) {
			handedOff++
			if r.URL.String() != target || r.Host != "indexer.test:8080" {
				t.Errorf("alternate transport lost original authority, path or query: URL=%s Host=%q", r.URL, r.Host)
			}
			if !slices.Equal(route.Addresses, []string{"192.0.2.10", "2001:db8::11"}) {
				t.Errorf("handoff addresses = %v, want the normalized validated IPv4 and IPv6 addresses", route.Addresses)
			}
			if route.Proxy == nil || route.Proxy.String() != proxyURL.String() || route.ProxyDial == nil {
				return nil, errors.New("handoff lost the configured proxy route")
			}
			if route.ResponseHeaderTimeout != headerTimeout || route.MaxResponseHeaderBytes != headerLimit {
				t.Errorf("handoff header timeout = %v and limit = %d, want %v and %d", route.ResponseHeaderTimeout, route.MaxResponseHeaderBytes, headerTimeout, headerLimit)
			}
			if _, err := route.ProxyDial(r.Context(), "tcp", route.Proxy.Host); !errors.Is(err, proxyDialResult) {
				return nil, fmt.Errorf("proxy dial returned %v, want the injected dial result", err)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("alternate"))}, nil
		},
	}
	req, err := http.NewRequestWithContext(WithTrustedOrigin(t.Context(), origin), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := indexerTransportTestBody(t, guard.Client(&http.Client{Transport: base, Timeout: 3 * time.Second}), req); got != "alternate" {
		t.Fatalf("response = %q, want alternate", got)
	}
	if lookedUp != 1 || selected != 1 || handedOff != 1 || proxyDials != 1 {
		t.Fatalf("wanted one lookup, selection, handoff and proxy dial, got %d/%d/%d/%d", lookedUp, selected, handedOff, proxyDials)
	}
}

func TestIndexerTransportKeepsOwnerPrivateRouteDirect(t *testing.T) {
	const origin = "http://indexer.lan:8090"
	guard := &Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.25"), netip.MustParseAddr("fd00::25")}, nil
		},
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("unexpected native dial to %s", addr)
		},
		IndexerTransport: func(_ *http.Request, route IndexerRoute) (*http.Response, error) {
			if route.Proxy != nil || !slices.Equal(route.Addresses, []string{"10.0.0.25", "fd00::25"}) {
				return nil, fmt.Errorf("unexpected private route: addresses=%v proxy=%v", route.Addresses, route.Proxy)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("private direct"))}, nil
		},
	}
	base := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		return nil, errors.New("trusted non-public destination should stay direct")
	}}
	req, err := http.NewRequestWithContext(WithTrustedOrigin(t.Context(), origin), http.MethodGet, origin+"/caps", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := indexerTransportTestBody(t, guard.Client(&http.Client{Transport: base, Timeout: 3 * time.Second}), req); got != "private direct" {
		t.Fatalf("response = %q, want private direct", got)
	}
}

func TestIndexerTransportKeepsChosenProxy(t *testing.T) {
	for _, tc := range []struct {
		name, protocol string
		forward        bool
	}{
		{name: "native fallback", protocol: "HTTP/1.1"},
		{name: "alternate forward proxy", protocol: "HTTP/1.0", forward: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testIndexerChosenProxy(t, tc.forward, tc.protocol) })
	}
}

func testIndexerChosenProxy(t *testing.T, forward bool, protocol string) {
	t.Helper()
	var selectorCalls, alternateCalls, proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if got := r.URL.Host; got != "192.0.2.20:8080" {
			t.Errorf("proxy target = %q, want validated IP:port", got)
		}
		if r.Proto != protocol {
			t.Errorf("proxy protocol = %s, want %s", r.Proto, protocol)
		}
		fmt.Fprint(w, "proxied")
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	guard := &Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.0.2.20")}, nil
		},
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("unexpected direct fallback to %s", addr)
		},
		IndexerTransport: func(r *http.Request, route IndexerRoute) (*http.Response, error) {
			alternateCalls.Add(1)
			if route.Proxy == nil || route.Proxy.String() != proxyURL.String() {
				t.Errorf("alternate transport received wrong route: %v", route.Proxy)
			}
			if forward {
				if route.ForwardHTTP == nil {
					return nil, errors.New("validated plain HTTP proxy route cannot forward")
				}
				return route.ForwardHTTP(r, "HTTP/1.0")
			}
			return nil, nil
		},
	}
	base := &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		if selectorCalls.Add(1) != 1 {
			return nil, errors.New("native fallback selected a different route")
		}
		return proxyURL, nil
	}}
	const origin = "http://indexer.test:8080"
	req, err := http.NewRequestWithContext(WithTrustedOrigin(t.Context(), origin), http.MethodGet, origin+"/caps", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := indexerTransportTestBody(t, guard.Client(&http.Client{Transport: base, Timeout: 3 * time.Second}), req); got != "proxied" {
		t.Fatalf("response = %q, want proxied", got)
	}
	if selectorCalls.Load() != 1 || alternateCalls.Load() != 1 || proxyHits.Load() != 1 {
		t.Fatalf("selections=%d handoffs=%d proxy hits=%d, want one each", selectorCalls.Load(), alternateCalls.Load(), proxyHits.Load())
	}
}

func TestIndexerTransportDoesNotFollowOffOrigin(t *testing.T) {
	owned := netip.MustParseAddr("198.51.100.1")
	offOrigin := netip.MustParseAddr("192.0.2.21")
	private := netip.MustParseAddr("10.0.0.20")
	var nativeHits, alternateHits atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeHits.Add(1)
		fmt.Fprint(w, r.Host)
	}))
	t.Cleanup(fixture.Close)
	_, port, err := net.SplitHostPort(fixture.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	const expectedNativeHits = 3
	selectedHost := "indexer.test:" + port
	selectedOrigin := "https://" + selectedHost
	regularHost := "feed.test:" + port
	guard := &Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "indexer.test":
				return []netip.Addr{owned}, nil
			case "feed.test":
				return []netip.Addr{offOrigin}, nil
			case "split.test":
				return []netip.Addr{offOrigin, private}, nil
			default:
				return nil, fmt.Errorf("unexpected lookup of %s", host)
			}
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != net.JoinHostPort(owned.String(), port) && addr != net.JoinHostPort(offOrigin.String(), port) {
				return nil, fmt.Errorf("unexpected dial to %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, fixture.Listener.Addr().String())
		},
		IndexerTransport: func(r *http.Request, route IndexerRoute) (*http.Response, error) {
			// The adapter additionally limits its selection to the exact scheme.
			if r.URL.Scheme != "https" && r.URL.Host == selectedHost {
				return nil, nil
			}
			alternateHits.Add(1)
			if r.URL.Host != selectedHost || !slices.Equal(route.Addresses, []string{owned.String()}) {
				return nil, fmt.Errorf("unexpected alternate request for %s via %v", r.URL, route.Addresses)
			}
			redirects := map[string]string{
				"/off-host":   "http://" + regularHost + "/destination",
				"/off-scheme": "http://" + selectedHost + "/destination",
				"/mixed-dns":  "http://split.test:" + port + "/destination",
			}
			location, ok := redirects[r.URL.Path]
			if !ok {
				return nil, errors.New("unexpected request to alternate at destination")
			}
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {location}}, Body: http.NoBody}, nil
		},
	}
	client := guard.Client(&http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second})
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/off-host", regularHost},
		{"/off-scheme", selectedHost},
		{"/mixed-dns", ""},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			req, err := http.NewRequestWithContext(WithTrustedOrigin(t.Context(), selectedOrigin), http.MethodGet, selectedOrigin+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.body == "" {
				if resp, err := client.Do(req); !errors.Is(err, ErrBlocked) {
					if resp != nil && resp.Body != nil {
						resp.Body.Close()
					}
					t.Fatalf("mixed public/private DNS err = %v, want ErrBlocked", err)
				}
				return
			}
			if got := indexerTransportTestBody(t, client, req); got != tc.body {
				t.Fatalf("response = %q, want native destination %q", got, tc.body)
			}
		})
	}
	// An ordinary SafeFetch trusted-host grant is not the selected indexer.
	ctx := WithTrustedHosts(t.Context(), []string{regularHost})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+regularHost+"/direct", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := indexerTransportTestBody(t, client, req); got != regularHost {
		t.Fatalf("trusted-host response = %q, want native destination %q", got, regularHost)
	}
	if nativeHits.Load() != expectedNativeHits || alternateHits.Load() != 3 {
		t.Fatalf("native hits=%d and alternate hits=%d, want %d and 3", nativeHits.Load(), alternateHits.Load(), expectedNativeHits)
	}
}
