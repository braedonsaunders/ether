package newznab

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AIOStreams/impersonate/profile"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestImpersonateLocal(t *testing.T) {
	binary := os.Getenv("ETHER_TEST_IMPERSONATE")
	if binary == "" {
		t.Skip("set ETHER_TEST_IMPERSONATE to the local impersonate executable")
	}

	type observation struct {
		protocol string
		path     string
		query    string
	}
	requests := make(chan observation, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- observation{r.Proto, r.URL.Path, r.URL.RawQuery}
		switch r.URL.Query().Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps><server title="Ether test"/></caps>`)
		case "tvsearch":
			fmt.Fprint(w, loadFixture(t, "tv.xml", "http://127.0.0.1"))
		default:
			fmt.Fprint(w, `<?xml version="1.0"?><nzb><file/></nzb>`)
		}
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := wireConfig(server.URL)
	cfg.APIKey = "fixture"
	client := New(cfg, nil, Options{})
	if _, err := client.Caps(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Search(ctx, tvSearch()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.FetchNZB(ctx, core.Release{ID: "fixture", Name: "Fixture", NZBURL: server.URL + "/fixture.nzb"}); err != nil {
		t.Fatal(err)
	}

	originals := make([]observation, 0, len(requests))
	for len(requests) > 0 {
		originals = append(originals, <-requests)
	}
	if len(originals) != 3 {
		t.Fatalf("expected three fixture requests, got %d", len(originals))
	}
	for index, operation := range []string{"caps", "search", "nzb"} {
		t.Run(operation, func(t *testing.T) {
			standard := originals[index]
			target := server.URL + standard.path
			if standard.query != "" {
				target += "?" + standard.query
			}
			// Only the test-owned server can supply the destination.
			cmd := exec.CommandContext(ctx, binary, "fetch", "-profile", "nzbget", target)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("local impersonate fetch: %v\n%s", err, output)
			}
			select {
			case delegated := <-requests:
				if delegated.path != standard.path || delegated.query != standard.query {
					t.Fatalf("request target changed: standard=%+v impersonate=%+v", standard, delegated)
				}
				if delegated.protocol != "HTTP/1.0" {
					t.Fatalf("NZBGet profile negotiated %s", delegated.protocol)
				}
				t.Logf("observed protocol: Ether=%s impersonate=%s", standard.protocol, delegated.protocol)
			case <-ctx.Done():
				t.Fatal("local server did not receive the impersonate request")
			}
		})
	}
}

func TestConfiguredImpersonateTransport(t *testing.T) {
	type observation struct {
		protocol string
		agent    string
		query    string
		path     string
	}
	requests := make(chan observation, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- observation{r.Proto, r.UserAgent(), r.URL.RawQuery, r.URL.Path}
		switch r.URL.Query().Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps><server title="Ether test"/></caps>`)
		case "tvsearch":
			fmt.Fprint(w, loadFixture(t, "tv.xml", "http://127.0.0.1"))
		default:
			fmt.Fprint(w, `<?xml version="1.0"?><nzb><file/></nzb>`)
		}
	}))
	t.Cleanup(server.Close)

	cfg := wireConfig(server.URL)
	cfg.APIKey = "fixture"
	for _, tc := range []struct {
		protocol  string
		transport string
	}{
		{protocol: "HTTP/1.1"},
		{protocol: "HTTP/1.0", transport: config.IndexerTransportImpersonate},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg.Transport = tc.transport
			client := New(cfg, nil, Options{})
			if _, err := client.Caps(ctx); err != nil {
				t.Fatal(err)
			}
			if releases, err := client.Search(ctx, tvSearch()); err != nil || len(releases) == 0 {
				t.Fatalf("search: %d results, %v", len(releases), err)
			}
			if _, err := client.FetchNZB(ctx, core.Release{ID: "fixture", Name: "Fixture", NZBURL: server.URL + "/fixture.nzb"}); err != nil {
				t.Fatal(err)
			}
			for _, operation := range []struct {
				path string
				op   string
			}{{"/api", "caps"}, {"/api", "tvsearch"}, {"/fixture.nzb", ""}} {
				select {
				case got := <-requests:
					params, err := url.ParseQuery(got.query)
					if err != nil || got.path != operation.path || params.Get("t") != operation.op || got.protocol != tc.protocol || got.agent != client.clientIdentity().UserAgent {
						t.Fatalf("unexpected request: %+v (%v)", got, err)
					}
					if operation.op != "" && params.Get("apikey") != cfg.APIKey {
						t.Fatal("fixture API key missing")
					}
				case <-ctx.Done():
					t.Fatal("fixture did not observe request")
				}
			}
		})
	}
}

func TestLocalImpersonateTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.0" {
			http.Error(w, "unexpected profile", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `<caps><server title="Ether TLS fixture"/></caps>`)
	}))
	t.Cleanup(server.Close)

	cfg := wireConfig(server.URL)
	cfg.Transport = config.IndexerTransportImpersonate
	if _, err := New(cfg, nil, Options{}).Caps(t.Context()); err == nil {
		t.Fatal("untrusted fixture certificate accepted")
	}

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	verified := newImpersonateHTTPTransport(roots)
	t.Cleanup(verified.client.Close)
	for i := 0; i < 8; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			client := New(cfg, nil, Options{impersonate: verified, RequestTimeout: 3 * time.Second})
			if _, err := client.Caps(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestImpersonateRejectsMalformedRequests(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "fixture")
	}))
	t.Cleanup(server.Close)
	wire := sharedImpersonate()
	selected, _ := profile.Lookup("nzbget")
	for name, modify := range map[string]func(*http.Request){
		"Host override":            func(r *http.Request) { r.Host = "other.invalid" },
		"non-GET":                  func(r *http.Request) { r.Method = http.MethodPost },
		"raw query whitespace":     func(r *http.Request) { r.URL.RawQuery = "a=one two" },
		"header control character": func(r *http.Request) { r.Header.Set("X-Test", "a\r\nb") },
		"proxy authentication":     func(r *http.Request) { r.Header.Set("Proxy-Authorization", "fixture") },
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			modify(req)
			if response, err := wire.roundTripProfile(req, safefetch.IndexerRoute{Addresses: []string{"127.0.0.1"}}, selected); err == nil {
				response.Body.Close()
				t.Fatal("invalid fixture request was accepted")
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("fixture received %d invalid requests", hits.Load())
	}
}

func TestImpersonateIndexerIPv6(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.0" {
			t.Errorf("got %s, want HTTP/1.0", r.Proto)
		}
		fmt.Fprint(w, `<caps><server title="Ether IPv6 fixture"/></caps>`)
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	cfg := wireConfig(server.URL)
	cfg.Transport = config.IndexerTransportImpersonate
	client := New(cfg, nil, Options{})
	if _, err := client.Caps(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestImpersonateIndexerReload(t *testing.T) {
	protocols := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocols <- r.Proto
		fmt.Fprint(w, fakeNZB)
	}))
	t.Cleanup(server.Close)

	cfg := wireConfig(server.URL)
	client := New(cfg, nil, Options{})
	for _, tc := range []struct{ setting, protocol string }{
		{"", "HTTP/1.1"}, {config.IndexerTransportImpersonate, "HTTP/1.0"}, {"", "HTTP/1.1"},
	} {
		cfg.Transport = tc.setting
		client.UpdateConfig(cfg)
		if _, err := client.FetchNZB(t.Context(), core.Release{NZBURL: server.URL + "/nzb"}); err != nil {
			t.Fatal(err)
		}
		if got := <-protocols; got != tc.protocol {
			t.Fatalf("setting %q used %s, want %s", tc.setting, got, tc.protocol)
		}
	}
}

func TestImpersonateIndexerPrivateAddress(t *testing.T) {
	if os.Getenv("ETHER_TEST_PRIVATE_BIND") != "1" {
		t.Skip("set ETHER_TEST_PRIVATE_BIND=1 in the isolated Docker network")
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var privateIP net.IP
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err == nil && ip.To4() != nil && ip.IsPrivate() {
			privateIP = ip
			break
		}
	}
	if privateIP == nil {
		t.Fatal("isolated fixture expected a private IPv4 address")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(privateIP.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan string, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Proto
		fmt.Fprint(w, `<caps><server title="Private Ether fixture"/></caps>`)
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	cfg := selectedImpersonateConfig(server.URL)
	cfg.ID = "private-fixture"
	client := New(cfg, nil, Options{RequestTimeout: 3 * time.Second})
	if _, err := client.Caps(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := <-received; got != "HTTP/1.0" {
		t.Fatalf("private address used %s, want HTTP/1.0", got)
	}
}

func TestImpersonateWireProfiles(t *testing.T) {
	protocol := make(chan string, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocol <- r.Proto + "/" + r.TLS.NegotiatedProtocol
		fmt.Fprint(w, `<caps><server title="Ether profile fixture"/></caps>`)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	server.StartTLS()
	t.Cleanup(server.Close)

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	backend := newImpersonateHTTPTransport(roots)
	t.Cleanup(backend.client.Close)
	protocols := map[string]string{
		"sonarr": "HTTP/2.0/h2", "radarr": "HTTP/2.0/h2", "prowlarr": "HTTP/2.0/h2",
		"nzbhydra2": "HTTP/2.0/h2", "chrome": "HTTP/2.0/h2", "sabnzbd": "HTTP/1.1/http/1.1",
		"nzbget": "HTTP/1.0/",
	}
	for _, name := range profile.Names() {
		t.Run(name, func(t *testing.T) {
			cfg := wireConfig(server.URL)
			cfg.Transport = "impersonate:" + name
			if name == "nzbget" {
				cfg.Transport = config.IndexerTransportImpersonate
			}
			if _, err := New(cfg, nil, Options{impersonate: backend, RequestTimeout: 3 * time.Second}).Caps(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got, want := <-protocol, protocols[name]; got != want {
				t.Fatalf("%s negotiated %s, want %s", name, got, want)
			}
		})
	}
}
