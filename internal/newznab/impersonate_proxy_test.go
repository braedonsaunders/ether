package newznab

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/AIOStreams/impersonate/profile"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestImpersonateIndexerProxy(t *testing.T) {
	const domain = "example.com" // SAN of the Go httptest fixture certificate.
	const address = "192.0.2.10" // Reached only through the owned synthetic proxy.

	protocols := make(chan string, 1)
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocols <- r.Proto
		if r.Host != domain || r.TLS.ServerName != domain {
			t.Errorf("origin saw protocol %s, Host %q, SNI %q", r.Proto, r.Host, r.TLS.ServerName)
		}
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("proxy credentials reached the origin")
		}
		fmt.Fprint(w, `<caps><server title="Ether TLS fixture"/></caps>`)
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	t.Cleanup(origin.Close)
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	backend := newImpersonateHTTPTransport(roots)
	t.Cleanup(backend.client.Close)

	for _, tc := range []struct {
		indexerScheme string
		proxyTLS      bool
		sonarr        bool
	}{
		{"http", false, false},
		{"https", false, false},
		{"https", true, false}, {"https", true, true},
	} {
		t.Run(fmt.Sprintf("%s/proxyTLS_%t/sonarr_%t", tc.indexerScheme, tc.proxyTLS, tc.sonarr), func(t *testing.T) {
			proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Proxy-Authorization") != "Basic dGVzdDpmaXh0dXJl" {
					t.Error("configured proxy authentication missing")
				}
				if tc.indexerScheme == "http" {
					if !strings.HasPrefix(r.RequestURI, "http://"+address+":80/api?") || r.Proto != "HTTP/1.0" {
						t.Errorf("proxy received %s %s", r.Proto, r.RequestURI)
					}
					fmt.Fprint(w, `<caps><server title="Ether HTTP fixture"/></caps>`)
					return
				}
				if r.Method != http.MethodConnect || r.RequestURI != address+":443" {
					t.Errorf("proxy received %s %s", r.Method, r.RequestURI)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				forwardToTestOrigin(t, w, origin.Listener.Addr().String())
			}))
			if tc.proxyTLS {
				proxy.StartTLS()
			} else {
				proxy.Start()
			}
			t.Cleanup(proxy.Close)
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxyURL.User = url.UserPassword("test", "fixture")
			cfg := testConfig(tc.indexerScheme + "://" + domain)
			cfg.Transport = config.IndexerTransportImpersonate
			if tc.sonarr {
				cfg.Transport = "impersonate:sonarr"
			}
			selected, _ := profile.Lookup(cfg.ImpersonateProfile())
			c := New(cfg, nil, Options{})
			base := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
			c.guarded = (&safefetch.Guard{
				LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
					if host != domain {
						t.Fatalf("unexpected lookup of %q", host)
					}
					return []netip.Addr{netip.MustParseAddr(address)}, nil
				},
				UseIndexerTransport: c.useImpersonate,
				IndexerTransport: func(req *http.Request, route safefetch.IndexerRoute) (*http.Response, error) {
					return backend.roundTripProfile(req, route, selected)
				},
			}).Client(base)
			if _, err := c.Caps(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.indexerScheme == "https" {
				want := "HTTP/1.0"
				if tc.sonarr {
					want = "HTTP/2.0"
				}
				if got := <-protocols; got != want {
					t.Fatalf("origin used %s, want %s", got, want)
				}
			}
		})
	}
}

func forwardToTestOrigin(t *testing.T, w http.ResponseWriter, addr string) {
	t.Helper()
	upstream, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Error(err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	tunnel, buffer, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer tunnel.Close()
	if _, err := buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		t.Error(err)
		return
	}
	if err := buffer.Flush(); err != nil {
		t.Error(err)
		return
	}
	inDone := make(chan struct{})
	go func() {
		defer close(inDone)
		io.Copy(upstream, buffer)
		upstream.Close()
	}()
	io.Copy(tunnel, upstream)
	tunnel.Close()
	<-inDone
}
