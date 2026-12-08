package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestHostPacerLearnsAndRelaxes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hosts := NewHostLimiter(0)
		p := hosts.pacer("https://example.com:443")
		if err := p.wait(t.Context(), paceForeground, 0); err != nil || p.interval != 0 {
			t.Fatalf("first request should go unpaced: %v", err)
		}
		p.noteThrottle()
		if shared := hosts.pacer("https://example.com:443"); shared != p || shared.interval <= 0 {
			t.Fatal("throttle did not teach the host a pacing rate")
		}
		if other := hosts.pacer("https://example.org:443"); other.interval != 0 {
			t.Fatal("throttle paced another origin")
		}
		learned := p.interval
		time.Sleep(paceQuietPeriod)
		if relaxed := p.shortInterval(time.Now()); relaxed <= 0 || relaxed >= learned {
			t.Fatal("pacer did not gradually relax after a quiet period")
		}
		time.Sleep(24 * time.Hour)
		if p.shortInterval(time.Now()) != 0 {
			t.Fatal("pacer did not return to unpaced")
		}
	})
}

func TestPacerCancelledContextReturnsImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p pacer
		p.noteHeader(time.Minute, paceQuietPeriod)
		if err := p.wait(t.Context(), paceForeground, 0); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := p.wait(ctx, paceForeground, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		ctx, cancel = context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, ok := PacedRetryAfter(p.wait(ctx, paceForeground, 0)); !ok {
			t.Fatal("foreground turn beyond the deadline was not refused")
		}
	})
}

func TestCacheHitsBypassPacing(t *testing.T) {
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	req := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999}
	if _, err := c.Search(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	c.hosts.pacer(hostKey(f.server.URL)).noteHeader(time.Minute, paceQuietPeriod)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatalf("cached search: %v", err)
	}
}

func TestPaceKeySeparatesProxyFeedsAndSharesDirectOrigins(t *testing.T) {
	cases := []struct {
		raw, cfg, want string
	}{
		{raw: "https://api.example.com", cfg: "https://api.example.com", want: "https://api.example.com:443"},
		{raw: "https://api.example.com/api?t=movie", cfg: "https://api.example.com/api", want: "https://api.example.com:443"},
		{raw: "https://api.example.com/api/v1/api", cfg: "https://api.example.com/api/v1/api/", want: "https://api.example.com:443"},
		{raw: "http://prowlarr:9696/10/api?t=movie", cfg: "http://prowlarr:9696/10", want: "http://prowlarr:9696/10"},
		{raw: "http://prowlarr:9696/19/download?id=1", cfg: "http://prowlarr:9696/19/api", want: "http://prowlarr:9696/19"},
		{raw: "http://jackett:9117/api/v2.0/indexers/a/results/torznab/api", cfg: "http://jackett:9117/api/v2.0/indexers/a/results/torznab/", want: "http://jackett:9117/api/v2.0/indexers/a/results/torznab"},
		{raw: "http://jackett:9117/api/v2.0/indexers/b/results/torznab/api", cfg: "http://jackett:9117/api/v2.0/indexers/b/results/torznab/", want: "http://jackett:9117/api/v2.0/indexers/b/results/torznab"},
		{raw: "https://cdn.other.net/file.nzb", cfg: "http://prowlarr:9696/19", want: "https://cdn.other.net:443"},
	}
	for _, tc := range cases {
		if got := paceKey(tc.raw, tc.cfg); got != tc.want {
			t.Fatalf("paceKey(%q, %q) = %q, want %q", tc.raw, tc.cfg, got, tc.want)
		}
	}
}

func TestProxyFeedThrottleDoesNotPaceSiblingFeed(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/api":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		case "/2/api":
			if r.URL.Query().Get("t") == "get" {
				fmt.Fprint(w, fakeNZB)
				return
			}
			fmt.Fprint(w, loadFixture(t, "movie.xml", srv.URL+"/2"))
		case "/2/nzb":
			fmt.Fprint(w, fakeNZB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hosts := NewHostLimiter(0)
	cfg1 := testConfig(srv.URL + "/1")
	cfg1.ID = "prowlarr-1"
	cfg2 := testConfig(srv.URL + "/2")
	cfg2.ID = "prowlarr-2"
	c1 := New(cfg1, nil, Options{HostLimiter: hosts})
	c2 := New(cfg2, nil, Options{HostLimiter: hosts})

	req := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999}
	if _, err := c1.Search(t.Context(), req); err == nil {
		t.Fatal("feed 1 search unexpectedly succeeded")
	}

	p1 := hosts.pacer(c1.paceKey(cfg1.URL))
	p2 := hosts.pacer(c2.paceKey(cfg2.URL))
	if p1 == p2 {
		t.Fatal("proxy feeds shared the same pacer instance")
	}
	if p1.interval <= 0 {
		t.Fatalf("feed 1 pacer interval = %v, want > 0 after 429", p1.interval)
	}
	if p2.interval != 0 {
		t.Fatalf("feed 2 pacer interval = %v, want 0", p2.interval)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	rels, err := c2.Search(ctx, req)
	if err != nil || len(rels) == 0 {
		t.Fatalf("sibling feed search failed under feed 1 throttle: rels=%d err=%v", len(rels), err)
	}
	body, err := c2.FetchNZB(ctx, rels[0])
	if err != nil || len(body) == 0 {
		t.Fatalf("sibling feed FetchNZB failed under feed 1 throttle: len=%d err=%v", len(body), err)
	}
}
