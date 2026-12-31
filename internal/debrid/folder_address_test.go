package debrid

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

const folderPassword = "correct-horse-battery"

// A film is read from the address of its folder with the login, and the login
// goes nowhere else.
func TestReadFolderAddress(t *testing.T) {
	const size = 4 << 20
	var elsewhere http.Header
	var served atomic.Int64 // with the login
	var setting context.Context
	var change context.CancelFunc
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		elsewhere = req.Header.Clone()
		if req.URL.Path == "/back.mkv" {
			http.Redirect(w, req, "http://home.lan/dav/moved%20here.mkv", http.StatusFound)
			return
		}
		http.ServeContent(w, req, "x.mkv", time.Time{}, &patterned{size: size})
	}))
	t.Cleanup(public.Close)
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if user, password, _ := req.BasicAuth(); user != "me" || password != folderPassword {
			http.Error(w, "who?", http.StatusUnauthorized)
			return
		}
		served.Add(1)
		switch name := strings.TrimPrefix(req.URL.Path, "/dav/"); name {
		case "a b/Film #1.mkv", "moved here.mkv":
			http.ServeContent(w, req, "x.mkv", time.Time{}, &patterned{size: size})
		case "same.mkv":
			http.Redirect(w, req, "/dav/moved%20here.mkv", http.StatusFound)
		case "back.mkv":
			http.Redirect(w, req, "http://cdn.example/back.mkv", http.StatusFound)
		case "past the end.mkv":
			w.Header().Set("Content-Range", "bytes 0-4194304/4194304")
			w.Header().Set("Content-Length", "65536")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.CopyN(w, &patterned{size: size}, 64<<10)
		case "no size.mkv", "no range.mkv":
			if name == "no size.mkv" {
				w.Header().Set("Content-Range", "bytes 0-65535/*")
			}
			w.Header().Set("Content-Length", "65536")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.CopyN(w, &patterned{size: size}, 64<<10)
		case "changing.mkv":
			change()
			http.Redirect(w, req, "/dav/moved%20here.mkv", http.StatusFound)
		case "away.mkv":
			http.Redirect(w, req, "http://cdn.example/x.mkv?key=1", http.StatusFound)
		case "inside.mkv":
			http.Redirect(w, req, "http://other.lan/x.mkv", http.StatusFound)
		case "busy.mkv":
			w.Header().Set("Content-Length", "0")
		case "whole.mkv":
			_, _ = io.WriteString(w, "<html>")
		case "broken.mkv":
			http.Error(w, "x", http.StatusBadGateway)
		case "short.mkv":
			http.ServeContent(w, req, "x.mkv", time.Time{}, &patterned{size: 1000})
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(home.Close)
	hosts := map[string]string{"home.lan": "192.168.1.5", "cdn.example": publicIP, "other.lan": "192.168.1.6", "public.example": publicIP, "meta.example": "169.254.169.254"}
	s := &Service{}
	s.direct.guard = &safefetch.Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			ip, ok := hosts[host]
			if !ok {
				return nil, &net.DNSError{Name: host, IsNotFound: true}
			}
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			to := home
			if strings.HasPrefix(addr, publicIP) {
				to = public
			} else if strings.HasPrefix(addr, "192.168.1.6") {
				t.Error("a redirect reached another machine in the home network")
			}
			return new(net.Dialer).DialContext(ctx, network, to.Listener.Addr().String())
		},
	}
	setting, change = context.WithCancel(t.Context())
	defer change()
	want := make([]byte, 64<<10)
	for i := range want {
		want[i] = byte(i % 251)
	}
	for _, tc := range []struct {
		address, login, rel string
		fails               webfolder.Failure
	}{
		{"http://home.lan/dav", "me", "a b/Film #1.mkv", ""},
		{home.URL + "/dav", "me", "a b/Film #1.mkv", ""}, // this machine
		{"http://home.lan/dav", "me", "same.mkv", ""},
		{"http://home.lan/dav", "me", "away.mkv", ""},
		{"http://home.lan/dav", "me", "inside.mkv", webfolder.NotAllowed},
		{"http://home.lan/dav", "me", "back.mkv", webfolder.NotAllowed}, // home by way of another host
		{"http://home.lan/dav", "me", "past the end.mkv", webfolder.NoRanges},
		{"http://home.lan/dav", "me", "no size.mkv", webfolder.NoRanges},
		{"http://home.lan/dav", "me", "no range.mkv", webfolder.NoRanges},
		{"http://home.lan/dav", "me", "missing.mkv", webfolder.NotFound},
		{"http://home.lan/dav", "me", "whole.mkv", webfolder.NoRanges},
		{"http://home.lan/dav", "me", "busy.mkv", webfolder.NoAnswer},
		{"http://home.lan/dav", "me", "broken.mkv", webfolder.Broken},
		{"http://home.lan/dav", "me", "short.mkv", webfolder.Different},
		{"http://home.lan/dav", "", "a b/Film #1.mkv", webfolder.LoginRefused},
		{"http://public.example/dav", "me", "x.mkv", webfolder.OpenLogin},
		{"http://public.example/dav", "", "x.mkv", ""},
		{"http://meta.example/dav", "", "x.mkv", webfolder.NotAllowed},
		{"http://169.254.169.254/dav", "", "x.mkv", webfolder.NotAllowed},
		{"http://nowhere.lan/dav", "me", "x.mkv", webfolder.NoAnswer},
	} {
		elsewhere = nil
		password := ""
		if tc.login != "" {
			password = folderPassword
		}
		address, err := webfolder.Parse(tc.address, tc.login, password)
		if err != nil {
			t.Fatalf("%s: %v", tc.address, err)
		}
		a := webfolder.Grant{Address: address, Until: setting}
		head, total, err := readPart(t.Context(), s, a, tc.rel, 0, int64(len(want)))
		if tc.fails != "" {
			if err != tc.fails {
				t.Errorf("%s %s: %v, want %v", tc.address, tc.rel, err, tc.fails)
			}
		} else if err != nil || total != size || !bytes.Equal(head, want) {
			t.Errorf("%s %s: %d bytes of %d, %v", tc.address, tc.rel, len(head), total, err)
		} else if tail, total, err := readPart(t.Context(), s, a, tc.rel, 251*1000, 500); err != nil || total != size || !bytes.Equal(tail, want[:500]) {
			t.Errorf("%s %s: in the middle: %d bytes of %d, %v", tc.address, tc.rel, len(tail), total, err)
		}
		if elsewhere != nil && (elsewhere.Get("Authorization") != "" || elsewhere.Get("Referer") != "" || elsewhere.Get("Range") == "") {
			t.Errorf("%s %s: another host was sent %v", tc.address, tc.rel, elsewhere)
		}
		p, _ := folderPayload(a, tc.rel)
		if raw := string(p.Encode()); strings.Contains(raw, folderPassword) || strings.Contains(raw, "Authorization") {
			t.Errorf("the payload keeps the login: %s", raw)
		}
	}
	address, err := webfolder.Parse("http://home.lan/dav", "me", folderPassword)
	if err != nil {
		t.Fatal(err)
	}
	a := webfolder.Grant{Address: address, Until: setting}
	// A film that a redirect moved is asked for at its new host from then on.
	// That one has no way into the home network.
	p, _ := folderPayload(a, "back.mkv")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://cdn.example/back.mkv", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := s.directRequest(s.direct.primary, prepareDirect(req, p), p); !errors.Is(err, safefetch.ErrBlocked) {
		t.Errorf("another host led into the home network: %v", err)
		if err == nil {
			_ = resp.Body.Close()
		}
	}
	// The owner takes the login away while the service answers with a redirect.
	served.Store(0)
	for range 2 {
		if _, _, err := readPart(t.Context(), s, a, "changing.mkv", 0, 1000); err != webfolder.Changed {
			t.Errorf("with a login that was taken away: %v", err)
		}
	}
	if n := served.Load(); n != 1 {
		t.Errorf("%d requests, want the first one only", n)
	}
}

// readPart reads a part of a film as a play or a test of the address does.
func readPart(ctx context.Context, s *Service, a webfolder.Grant, rel string, off, n int64) ([]byte, int64, error) {
	part, err := s.OpenFolderAddress(ctx, a, rel, off, n)
	if err != nil {
		return nil, 0, err
	}
	defer part.Body.Close()
	got := make([]byte, n)
	if _, err := io.ReadFull(part.Body, got); err != nil {
		return nil, part.Size, webfolder.NoAnswer
	}
	return got, part.Size, nil
}
