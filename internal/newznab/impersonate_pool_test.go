package newznab

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AIOStreams/impersonate/profile"
	"github.com/AIOStreams/impersonate/transport"
)

func newPoolTLSFixture(tb testing.TB, handler http.Handler) (*url.URL, *x509.CertPool, *atomic.Int64) {
	tb.Helper()
	var accepted atomic.Int64
	server := httptest.NewUnstartedServer(handler)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	server.EnableHTTP2 = true
	server.StartTLS()
	tb.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		tb.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return target, roots, &accepted
}

func newPoolFixtureTransport(tb testing.TB, roots *x509.CertPool, name string) (*transport.Client, *profile.Profile) {
	tb.Helper()
	selected, ok := profile.Lookup(name)
	if !ok {
		tb.Fatalf("fixture profile %q unavailable", name)
	}
	client := transport.New(transport.Options{RootCAs: roots})
	tb.Cleanup(client.Close)
	return client, selected
}

func TestImpersonateHTTP1ConnectionReuse(t *testing.T) {
	for _, tc := range []struct {
		profile     string
		protocol    string
		connections int64
	}{
		{profile: "sabnzbd", protocol: "HTTP/1.1", connections: 1},
		{profile: "nzbget", protocol: "HTTP/1.0", connections: 3},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			target, roots, accepted := newPoolTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, r.Proto)
			}))
			client, selected := newPoolFixtureTransport(t, roots, tc.profile)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req := transport.Request{Method: http.MethodGet, URL: target, Profile: selected, Addresses: []string{target.Hostname()}}
			for range 3 {
				if err := readFixtureProtocol(ctx, client, &req, tc.protocol); err != nil {
					t.Fatal(err)
				}
			}
			if got := accepted.Load(); got != tc.connections {
				t.Fatalf("fixture accepted %d TCP connections, want %d", got, tc.connections)
			}
		})
	}
}

func TestImpersonateHTTP2Multiplexes(t *testing.T) {
	const parallel = 8
	arrived := make(chan struct{}, parallel)
	release := make(chan struct{})
	target, roots, accepted := newPoolTLSFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
			fmt.Fprint(w, r.Proto)
		case <-r.Context().Done():
		}
	}))
	client, selected := newPoolFixtureTransport(t, roots, "radarr")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := transport.Request{Method: http.MethodGet, URL: target, Profile: selected, Addresses: []string{target.Hostname()}}
	results := make(chan error, parallel)
	for range parallel {
		go func() { results <- readFixtureProtocol(ctx, client, &req, "HTTP/2.0") }()
	}

	// The handler waits before writing headers. Each request must reach the
	// server while the other streams still occupy the same live connection.
	var arriveErr error
waitForRequests:
	for i := range parallel {
		select {
		case <-arrived:
		case <-ctx.Done():
			arriveErr = fmt.Errorf("%d of %d streams reached the fixture before the deadline", i, parallel)
			break waitForRequests
		}
	}
	close(release)
	for range parallel {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if arriveErr != nil {
		t.Fatal(arriveErr)
	}
	if got := accepted.Load(); got != 1 {
		t.Fatalf("fixture accepted %d TCP connections for %d streams, want 1", got, parallel)
	}
}

func readFixtureProtocol(ctx context.Context, client *transport.Client, req *transport.Request, want string) error {
	resp, err := client.Do(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK || string(body) != want {
		return fmt.Errorf("fixture returned status %d and protocol %q, want 200 and %q", resp.StatusCode, body, want)
	}
	return nil
}

func BenchmarkImpersonateLocalTLS(b *testing.B) {
	for _, name := range []string{"net_http", "radarr", "nzbget"} {
		for _, mode := range []string{"serial", "parallel"} {
			b.Run(name+"/"+mode, func(b *testing.B) {
				target, roots, accepted := newPoolTLSFixture(b, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					io.WriteString(w, `<caps><server title="Ether test"/></caps>`)
				}))
				fetch := preparePoolBenchmark(b, target, roots, name)
				b.ReportAllocs()
				b.ResetTimer()
				if mode == "parallel" {
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							if err := fetch(); err != nil {
								b.Error(err)
								return
							}
						}
					})
				} else {
					for range b.N {
						if err := fetch(); err != nil {
							b.Fatal(err)
						}
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(accepted.Load())/float64(b.N), "TCP/op")
			})
		}
	}
}

func preparePoolBenchmark(b *testing.B, target *url.URL, roots *x509.CertPool, name string) func() error {
	b.Helper()
	if name == "net_http" {
		wire := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: roots}}
		client := &http.Client{Transport: wire, Timeout: 5 * time.Second}
		b.Cleanup(client.CloseIdleConnections)
		return func() error {
			req, err := http.NewRequestWithContext(b.Context(), http.MethodGet, target.String(), nil)
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			return drainFixtureResponse(resp.StatusCode, resp.Body)
		}
	}
	client, selected := newPoolFixtureTransport(b, roots, name)
	return func() error {
		ctx, cancel := context.WithTimeout(b.Context(), 5*time.Second)
		defer cancel()
		req := transport.Request{Method: http.MethodGet, URL: target, Profile: selected, Addresses: []string{target.Hostname()}}
		resp, err := client.Do(ctx, &req)
		if err != nil {
			return err
		}
		return drainFixtureResponse(resp.StatusCode, resp.Body)
	}
}

func drainFixtureResponse(status int, body io.ReadCloser) error {
	defer body.Close()
	if status != http.StatusOK {
		return fmt.Errorf("fixture returned status %d", status)
	}
	_, err := io.Copy(io.Discard, body)
	return err
}
