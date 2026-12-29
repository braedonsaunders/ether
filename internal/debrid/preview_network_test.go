package debrid

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// Change only the wire and trust roots. The engine keeps its own TLS
// handshakes, HTTP versions, redirect checks and connection pools.
func TestPreviewPaceTLS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hops atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/play" {
				if r.ProtoMajor != 2 {
					t.Errorf("play used %s", r.Proto)
				}
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(429)
				return
			}
			if r.ProtoMajor != 1 {
				t.Errorf("preview used %s", r.Proto)
			}
			hops.Add(1)
			if r.URL.Path == "/file" {
				http.Redirect(w, r, "/hop", 302)
				return
			}
			w.WriteHeader(500)
		}))
		srv.EnableHTTP2 = true
		srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
		wire := srv.Client().Transport.(*http.Transport)
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := wire.DialTLSContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return c.(*tls.Conn).NetConn(), nil
		}
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		base := http.DefaultTransport
		tr := base.(*http.Transport).Clone()
		tr.TLSClientConfig.RootCAs = roots
		http.DefaultTransport = tr
		s := previewTestFile(t, config.DebridRealDebrid, EngineOptions{Cache: &previewTestCache{memCache: newMemCache()}, dialMedia: dial})
		http.DefaultTransport = base
		s.f.pl.URL = "https://127.0.0.1/file"
		e := s.f.e
		defer e.hc.CloseIdleConnections()
		ctx := safefetch.WithTrustedHosts(t.Context(), []string{"127.0.0.1"})
		var charged int64
		budget := core.WithQuotaBudget(ctx, func(_ context.Context, _, _ string, n int64) error { charged += n; return nil })
		start := time.Now()
		cost, err := s.FillPreview(budget, 2*testBlock+1, 1)
		if cost.Requests != 2 || charged != 2*testBlock || hops.Load() != 2 || time.Since(start) != 5*time.Second {
			t.Fatalf("hops %d, charged %d, cost %+v, elapsed %v: %v", hops.Load(), charged, cost, time.Since(start), err)
		}
		raw := "https://127.0.0.1/play"
		req, _ := http.NewRequestWithContext(e.providerMediaContext(ctx, "account", raw), http.MethodGet, raw, nil)
		resp, err := e.doMediaRequest(e.hc, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		time.Sleep(5 * time.Second)
		if cost, err = s.FillPreview(budget, 3*testBlock, 1); cost.Requests != 0 || charged != 2*testBlock || hops.Load() != 2 {
			t.Fatalf("play's refusal ignored: %+v, %v", cost, err)
		}
	})
}
