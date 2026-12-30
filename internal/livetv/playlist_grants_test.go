package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

func TestPluginRelayPreservesExplicitPlaybackGrants(t *testing.T) {
	const (
		panel  = "https://panel.example/master.m3u8"
		tuner  = "http://tuner.local:8080/master.m3u8"
		cdn    = "http://cdn.example/media.m3u8"
		public = "http://public.example/media.m3u8"
		lan    = "http://piece.local:8081/media.m3u8"
	)
	for _, row := range []struct {
		name, start, variant, piece  string
		variantAllowed, pieceAllowed bool
	}{
		{"approved HTTP CDN", panel, cdn, "http://cdn.example/piece.ts", true, true},
		{"two approved LAN addresses", tuner, lan, "http://piece.local:8081/piece.ts", true, true},
		{"redirect between approved LAN addresses", tuner, "http://tuner.local:8080/redirect.m3u8", "http://piece.local:8081/piece.ts", true, true},
		{"public start to approved LAN", panel, "https://piece.local:8081/media.m3u8", "", false, false},
		{"public playlist to approved LAN", tuner, public, "http://piece.local:8081/piece.ts", true, false},
		{"public redirect to approved LAN", tuner, public + "?redirect", "", false, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Host == "panel.example" || req.Host == "tuner.local:8080" {
					if req.Header.Get("Authorization") != "Bearer provider-secret" {
						t.Error("start lost its credentials")
					}
					if req.URL.Path == "/redirect.m3u8" {
						http.Redirect(w, req, lan, http.StatusFound)
					} else {
						fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n%s\n", row.variant)
					}
					return
				}
				if req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("X-Provider-Secret") != "" {
					t.Error("source credentials reached another origin")
				}
				if req.URL.RawQuery == "redirect" {
					http.Redirect(w, req, lan, http.StatusFound)
				} else if req.URL.Path == "/media.m3u8" {
					fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n%s\n#EXT-X-ENDLIST\n", row.piece)
				} else {
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = io.WriteString(w, "media")
				}
			})
			httpServer := httptest.NewServer(handler)
			defer httpServer.Close()
			tlsServer := httptest.NewTLSServer(handler)
			defer tlsServer.Close()
			rt := tlsServer.Client().Transport.(*http.Transport).Clone()
			rt.Proxy = nil
			rt.TLSClientConfig.ServerName = "example.com"
			guard := &safefetch.Guard{
				LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
					ip := "192.0.2.1"
					if strings.HasSuffix(host, ".local") {
						ip = "192.168.0.1"
					}
					return []netip.Addr{netip.MustParseAddr(ip)}, nil
				},
				Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
					host, port, err := net.SplitHostPort(addr)
					if err != nil {
						return nil, err
					}
					if host == "192.168.0.1" && port == "8081" && (!row.variantAllowed || !row.pieceAllowed) {
						t.Error("forbidden LAN address reached the dialer")
						return nil, errors.New("unexpected LAN dial")
					}
					target := httpServer.Listener.Addr().String()
					if port == "443" {
						target = tlsServer.Listener.Addr().String()
					}
					return (&net.Dialer{}).DialContext(ctx, network, target)
				},
			}
			s := testService(t, Options{})
			s.pluginStreamClient = guard.Client(&http.Client{Transport: rt})
			t.Cleanup(s.pluginStreamClient.CloseIdleConnections)
			ctx := t.Context()
			mgr, err := plugins.New(plugins.Deps{DB: s.o.DB})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(mgr.CloseRuntimes)
			manifest := []byte(`{"id":"example.channels","version":"1.0.0","name":"Channels","ether":{"protocol":1,"kind":"extension","summary":"Fixture channels","runtime":{"kind":"hosted","entry":"plugin.js"},"permissions":{"network":["operator","public.example"]}}}`)
			p, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: manifest, Files: map[string][]byte{"plugin.js": []byte("// fixture")}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.Install(ctx, p, plugins.InstallOptions{Grants: plugins.Grants{
				OperatorHosts: []string{"panel.example"}, LocalHosts: []string{"tuner.local:8080", "piece.local:8081"},
			}}); err != nil {
				t.Fatal(err)
			}
			s.SetPluginStreamURLAuthorizer(mgr.AuthorizeLivePlaybackRequest)
			_, err = s.o.DB.ExecContext(ctx, "INSERT INTO livetv_sources(id,data) VALUES(?,?)", "panel",
				`{"id":"panel","kind":"plugin:example.channels/channels","playbackCdnDomains":["cdn.example"]}`)
			if err != nil {
				t.Fatal(err)
			}
			headers := http.Header{"Authorization": {"Bearer provider-secret"}, "Cookie": {"provider=secret"}, "X-Provider-Secret": {"secret"}}
			input := StreamSource{ID: "main", URL: row.start, Enabled: true}
			ss := &session{info: SessionInfo{Channel: Channel{ID: "playlist-grants", SourceID: "panel"}}, ctx: ctx, archiveInput: true}
			if err := s.grantInputForContext(ctx, ss, input, headers, false, 0); err != nil {
				t.Fatal(err)
			}
			defer s.revokeInput(ss)
			root, err := s.relayInput(ss)
			if err != nil {
				t.Fatal(err)
			}
			code, _, body := relayGet(t, root, nil)
			variants := playlistURIs(body)
			if code != http.StatusOK || len(variants) != 1 {
				t.Fatalf("master playlist: status=%d variants=%d", code, len(variants))
			}
			code, _, body = relayGet(t, variants[0], nil)
			if !row.variantAllowed {
				if code != http.StatusBadGateway {
					t.Fatalf("forbidden variant: status=%d", code)
				}
				return
			}
			pieces := playlistURIs(body)
			if code != http.StatusOK || len(pieces) != 1 {
				t.Fatalf("variant playlist: status=%d pieces=%d", code, len(pieces))
			}
			code, _, body = relayGet(t, pieces[0], nil)
			if row.pieceAllowed {
				if code != http.StatusOK || body != "media" {
					t.Fatalf("approved piece: status=%d body=%q", code, body)
				}
			} else if code != http.StatusBadGateway {
				t.Fatalf("forbidden piece after public hop: status=%d", code)
			}
		})
	}
}

func TestPluginRelayPreservesStremioLANOrigin(t *testing.T) {
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		t.Error("an unapproved home address received a request")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer foreign.Close()
	addon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/master.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/variant.m3u8\n")
		case "/variant.m3u8":
			http.Redirect(w, req, "/media.m3u8", http.StatusFound)
		case "/media.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n/piece.ts\n#EXT-X-ENDLIST\n")
		case "/other.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n%s/piece.ts\n#EXT-X-ENDLIST\n", foreign.URL)
		case "/piece.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			fmt.Fprint(w, "media")
		default:
			http.NotFound(w, req)
		}
	}))
	defer addon.Close()
	s := testService(t, Options{HTTPClient: addon.Client()})
	ctx := t.Context()
	mgr, err := plugins.New(plugins.Deps{DB: s.o.DB})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.CloseRuntimes)
	p, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind: "url", URL: addon.URL + "/manifest.json", LAN: true,
		Manifest: []byte(`{"id":"example.addon","version":"1.0.0","name":"Channels","resources":["stream"],"types":["tv"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, p, plugins.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.SetPluginStreamURLAuthorizer(mgr.AuthorizeLivePlaybackRequest)
	_, err = s.o.DB.ExecContext(ctx, "INSERT INTO livetv_sources(id,data) VALUES(?,?)", "addon",
		fmt.Sprintf(`{"id":"addon","kind":"plugin:%s/channels"}`, rec.ID))
	if err != nil {
		t.Fatal(err)
	}
	root := func(t *testing.T, path string) string {
		t.Helper()
		input := StreamSource{ID: "main", URL: addon.URL + path, Enabled: true}
		ss := &session{info: SessionInfo{Channel: Channel{ID: "stremio-lan", SourceID: "addon"}}, ctx: ctx, archiveInput: true}
		if err := s.grantInputForContext(ctx, ss, input, make(http.Header), false, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.revokeInput(ss) })
		raw, err := s.relayInput(ss)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	playlist := func(t *testing.T, raw string) string {
		t.Helper()
		code, _, body := relayGet(t, raw, nil)
		refs := playlistURIs(body)
		if code != http.StatusOK || len(refs) != 1 {
			t.Fatalf("playlist: status=%d references=%d", code, len(refs))
		}
		return refs[0]
	}
	t.Run("own origin", func(t *testing.T) {
		variant := playlist(t, root(t, "/master.m3u8"))
		piece := playlist(t, variant)
		code, _, body := relayGet(t, piece, nil)
		if code != http.StatusOK || body != "media" {
			t.Fatalf("piece on installed origin: status=%d body=%q", code, body)
		}
	})
	t.Run("different home origin", func(t *testing.T) {
		piece := playlist(t, root(t, "/other.m3u8"))
		if code, _, _ := relayGet(t, piece, nil); code != http.StatusBadGateway {
			t.Fatalf("piece on another home origin: status=%d", code)
		}
	})
}
