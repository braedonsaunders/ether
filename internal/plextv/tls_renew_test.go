package plextv

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"sync"
	"testing"
)

// The TLS config is shared while the certificate stays the same, so clients
// resume their sessions. Installing a different certificate replaces the
// config and with it the session ticket keys: a session from before the
// change does not resume, and the client gets the new certificate in a full
// handshake. Installing the same certificate again changes nothing.
func TestSharedTLSConfigEndsSessionsOnNewCertificate(t *testing.T) {
	m, err := NewCertManager(CertManagerOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	roots := x509.NewCertPool()
	var last *CertBundle
	install := func() *x509.Certificate {
		b, err := GenerateSelfSigned(nil, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		last = b
		if err := m.Install(b); err != nil {
			t.Fatal(err)
		}
		roots.AddCert(b.Leaf)
		return b.Leaf
	}
	old := install()
	cfg := m.TLSConfig()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				s := tls.Server(c, m.TLSConfig())
				if s.Handshake() == nil {
					_, _ = s.Write([]byte{1})
					_, _ = io.Copy(io.Discard, s)
				}
			}()
		}
	}()
	dial := func(cache tls.ClientSessionCache) (*x509.Certificate, bool) {
		t.Helper()
		c, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{ServerName: "localhost", RootCAs: roots, ClientSessionCache: cache, MinVersion: tls.VersionTLS13})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		// Reading the byte also stores the session ticket sent before it.
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		st := c.ConnectionState()
		return st.PeerCertificates[0], st.DidResume
	}

	returning := tls.NewLRUClientSessionCache(4)
	if leaf, resumed := dial(returning); resumed || !leaf.Equal(old) {
		t.Fatalf("first connection: resumed=%v, old certificate=%v", resumed, leaf.Equal(old))
	}
	if _, resumed := dial(returning); !resumed {
		t.Fatal("a returning client did not resume")
	}

	if err := m.Install(last); err != nil {
		t.Fatal(err)
	}
	if m.TLSConfig() != cfg {
		t.Fatal("installing the same certificate again replaced the TLS config")
	}
	if _, resumed := dial(returning); !resumed {
		t.Fatal("a returning client did not resume after the same certificate was installed again")
	}

	renewed := install()
	if m.TLSConfig() == cfg {
		t.Fatal("the TLS config was kept across a certificate change")
	}
	if leaf, resumed := dial(returning); resumed || !leaf.Equal(renewed) {
		t.Fatalf("returning client after the change: resumed=%v, new certificate=%v", resumed, leaf.Equal(renewed))
	}
	if _, resumed := dial(returning); !resumed {
		t.Fatal("a returning client did not resume its new session")
	}
}

// Handshakes and resumptions run while certificates are installed (run with
// -race): every connection completes with one of the installed certificates.
func TestTLSConfigConcurrentWithInstall(t *testing.T) {
	m, err := NewCertManager(CertManagerOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	roots := x509.NewCertPool()
	var bundles []*CertBundle
	for range 4 {
		b, err := GenerateSelfSigned(nil, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		roots.AddCert(b.Leaf)
		bundles = append(bundles, b)
	}
	if err := m.Install(bundles[0]); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				s := tls.Server(c, m.TLSConfig())
				if s.Handshake() == nil {
					_, _ = s.Write([]byte{1})
					_, _ = io.Copy(io.Discard, s)
				}
			}()
		}
	}()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			cache := tls.NewLRUClientSessionCache(4)
			for range 20 {
				c, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{ServerName: "localhost", RootCAs: roots, ClientSessionCache: cache})
				if err != nil {
					t.Error(err)
					return
				}
				_, err = io.ReadFull(c, make([]byte, 1))
				c.Close()
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		for i := range 20 {
			if err := m.Install(bundles[i%len(bundles)]); err != nil {
				t.Error(err)
				return
			}
		}
	})
	wg.Wait()
}
