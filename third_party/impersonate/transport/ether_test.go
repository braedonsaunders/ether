package transport

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AIOStreams/impersonate/profile"
)

func TestProxyTargetAndDialHook(t *testing.T) {
	fixtureTLS := httptest.NewTLSServer(nil)
	t.Cleanup(fixtureTLS.Close)
	fixtures := &tls.Config{Certificates: fixtureTLS.TLS.Certificates}
	roots := x509.NewCertPool()
	roots.AddCert(fixtureTLS.Certificate())
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			const proxyHost = "proxy.example.com"
			const originHost = "origin.example.com"
			const address = proxyHost + ":8080"
			const pin = "192.0.2.8:8081"
			const origin = originHost + ":8081"
			proxyURL := &url.URL{Scheme: scheme, Host: address}
			server, fixture := net.Pipe()
			defer server.Close()
			defer fixture.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				defer fixture.Close()
				conn := fixture
				if scheme == "https" {
					proxyTLS := tls.Server(conn, fixtures)
					if err := checkFixtureTLS(ctx, proxyTLS, proxyHost); err != nil {
						done <- err
						return
					}
					conn = proxyTLS
				}
				if err := checkProxyOpen(scheme, pin, conn, bufio.NewReader(conn)); err != nil {
					done <- err
					return
				}
				originTLS := tls.Server(conn, fixtures)
				if err := checkFixtureTLS(ctx, originTLS, originHost); err != nil {
					done <- err
					return
				}
				request, err := http.ReadRequest(bufio.NewReader(originTLS))
				if err != nil {
					done <- err
					return
				}
				if request.Host != origin || request.URL.Path != "/fixture" {
					done <- fmt.Errorf("request got Host %q path %q", request.Host, request.URL.Path)
					return
				}
				_, err = io.WriteString(originTLS, "HTTP/1.0 200 OK\r\nContent-Length: 2\r\n\r\nOK")
				done <- err
			}()
			client := New(Options{RootCAs: roots})
			defer client.Close()
			selected, _ := profile.Lookup("nzbget")
			resp, err := client.Do(ctx, &Request{
				Method: http.MethodGet, URL: &url.URL{Scheme: "https", Host: origin, Path: "/fixture"},
				Profile: selected, Proxy: proxyURL, ProxyTarget: pin,
				TLSHandshakeTimeout: time.Second,
				ProxyDialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
					if network != "tcp" || addr != address {
						return nil, fmt.Errorf("proxy dial got %s %s", network, addr)
					}
					return server, nil
				},
			})
			if err != nil {
				select {
				case fixtureErr := <-done:
					t.Fatalf("transport got %v, fixture got %v", err, fixtureErr)
				default:
					t.Fatal(err)
				}
			}
			defer resp.Body.Close()
			if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "OK" {
				t.Fatalf("fixture body %q, err %v", body, err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if len(client.pools) != 0 {
				t.Fatal("HTTP/1.0 request kept a permanent pool entry")
			}
		})
	}
}

func checkFixtureTLS(ctx context.Context, conn *tls.Conn, serverName string) error {
	if err := conn.HandshakeContext(ctx); err != nil {
		return err
	}
	if got := conn.ConnectionState().ServerName; got != serverName {
		return fmt.Errorf("TLS SNI %q, want %q", got, serverName)
	}
	return nil
}

func checkProxyOpen(scheme, pin string, conn io.Writer, reader *bufio.Reader) error {
	if scheme == "http" || scheme == "https" {
		req, err := http.ReadRequest(reader)
		if err != nil {
			return err
		}
		if req.Method != http.MethodConnect || req.Host != pin {
			return fmt.Errorf("proxy got %s %q, want CONNECT %q", req.Method, req.Host, pin)
		}
		_, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
		return err
	}
	greeting := make([]byte, 3)
	if _, err := io.ReadFull(reader, greeting); err != nil {
		return err
	}
	if !slices.Equal(greeting, []byte{5, 1, 0}) {
		return fmt.Errorf("SOCKS greeting %v", greeting)
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return err
	}
	open := make([]byte, 10)
	if _, err := io.ReadFull(reader, open); err != nil {
		return err
	}
	if !slices.Equal(open, []byte{5, 1, 0, 1, 192, 0, 2, 8, 31, 145}) {
		return fmt.Errorf("SOCKS CONNECT bytes %v do not encode %s", open, pin)
	}
	_, err := conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}

func TestTLSHandshakeTimeout(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme+" proxy", func(t *testing.T) {
			conn, fixture := net.Pipe()
			defer conn.Close()
			defer fixture.Close()
			go func() {
				defer fixture.Close()
				if scheme == "http" {
					// Complete CONNECT, then let the origin handshake stall.
					if checkProxyOpen(scheme, "192.0.2.8:443", fixture, bufio.NewReader(fixture)) != nil {
						return
					}
				}
				_, _ = io.Copy(io.Discard, fixture)
			}()
			client := New(Options{})
			defer client.Close()
			selected, _ := profile.Lookup("nzbget")
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err := client.Do(ctx, &Request{
				Method: http.MethodGet, URL: &url.URL{Scheme: "https", Host: "origin.example.com"},
				Profile: selected, Proxy: &url.URL{Scheme: scheme, Host: "proxy.example.com"}, ProxyTarget: "192.0.2.8:443",
				ProxyDialContext:    func(context.Context, string, string) (net.Conn, error) { return conn, nil },
				TLSHandshakeTimeout: 50 * time.Millisecond,
			})
			if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				t.Fatalf("got %v with parent context %v, want the TLS handshake deadline", err, ctx.Err())
			}
		})
	}
}

func TestProxyTargetRequiresIPAndOriginPort(t *testing.T) {
	for _, address := range []string{"origin.test:443", "192.0.2.8:80", "[fe80::1%lo0]:443", "192.0.2.8:65536"} {
		r := Request{
			URL: &url.URL{Scheme: "https", Host: "origin.test"}, Proxy: &url.URL{Scheme: "http", Host: "proxy.test"},
			ProxyTarget: address,
		}
		if err := r.validateProxyTarget(); err == nil {
			t.Errorf("invalid target accepted: %s", address)
		}
	}
}

func TestHTTP1ResponseHeaderLimit(t *testing.T) {
	const limit = 128
	const early = "HTTP/1.1 103 Early Hints\r\nLink: </fixture>\r\n\r\n"
	body := strings.Repeat("a", 2048)
	final := fmt.Sprintf("HTTP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	t.Run("interim and final headers share one limit", func(t *testing.T) {
		_, err := exchangeHTTP1Fixture(t, strings.Repeat(early, 4)+final, limit, 0)
		if !errors.Is(err, errResponseHeadersTooLarge) {
			t.Fatalf("want response header size error, got %v", err)
		}
	})
	t.Run("body still streams", func(t *testing.T) {
		resp, err := exchangeHTTP1Fixture(t, early+final, limit, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || string(data) != body {
			t.Fatalf("got %d body bytes and error %v, want %d bytes", len(data), err, len(body))
		}
	})
	t.Run("header timeout", func(t *testing.T) {
		_, err := exchangeHTTP1Fixture(t, "", limit, 50*time.Millisecond)
		if !isTimeout(err) {
			t.Fatalf("want response header timeout, got %v", err)
		}
	})
}

func exchangeHTTP1Fixture(t *testing.T, data string, limit int64, timeout time.Duration) (*Response, error) {
	t.Helper()
	conn, fixture := net.Pipe()
	t.Cleanup(func() { conn.Close() })
	t.Cleanup(func() { fixture.Close() })
	go func() {
		defer fixture.Close()
		reader := bufio.NewReader(fixture)
		if _, err := http.ReadRequest(reader); err != nil {
			return
		}
		if data == "" {
			_, _ = reader.ReadByte() // wait for the timeout to close the connection
			return
		}
		_, _ = io.WriteString(fixture, data)
	}()
	selected, _ := profile.Lookup("nzbget")
	h1 := newH1Conn(&pool{profile: selected}, conn)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	t.Cleanup(cancel)
	return h1.roundTrip(ctx, &Request{
		Method: http.MethodGet, URL: &url.URL{Scheme: "http", Host: "origin.test"}, Profile: selected,
		MaxResponseHeaderBytes: limit, ResponseHeaderTimeout: timeout,
	})
}
