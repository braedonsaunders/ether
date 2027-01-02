package stremio

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// With a proxy on for add-ons, one in the owner's own network is asked directly, both
// when it is tested and when it is searched.
func TestAddonInTheOwnersNetworkIsAskedDirectly(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	previous := egress.Current()
	t.Cleanup(func() { egress.Set(previous) })
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the proxy was asked for %s", r.URL)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	egress.Set(egress.Policy{Enabled: true, Stremio: true, Proxy: proxyURL})
	streams := 0
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest.json" {
			fmt.Fprint(w, `{"id":"home","name":"Home","version":"1","resources":["stream"],"types":["movie"],"idPrefixes":["tt"]}`)
			return
		}
		streams++
		fmt.Fprint(w, `{"streams":[]}`)
	}))
	defer home.Close()
	guard := &safefetch.Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("172.18.0.5")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, home.Listener.Addr().String())
		},
	}
	s := NewServiceWithOptions(Options{Client: guard.OwnerClient(egress.Client(egress.CapStremio, defaultTimeout))})
	addon := config.Indexer{ID: "a", Name: "Home", Kind: config.IndexerKindStremio, URL: "http://addon:7000/manifest.json"}
	if err := s.Test(t.Context(), addon); err != nil {
		t.Error(err)
	}
	b, err := s.Backend(addon)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Search(t.Context(), core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}}, func(context.Context, string) error { return nil }); err != nil || streams != 1 {
		t.Errorf("asked for streams %d times: %v", streams, err)
	}
}
