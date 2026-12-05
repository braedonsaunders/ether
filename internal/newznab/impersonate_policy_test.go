package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

func selectedImpersonateConfig(origin string) config.Indexer {
	cfg := testConfig(origin)
	cfg.Transport = config.IndexerTransportImpersonate
	return cfg
}

func TestImpersonateIndexerRedirectPolicy(t *testing.T) {
	var foreignHits, proxyHits, nzbHits, sameOriginRedirects atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		fmt.Fprint(w, fakeNZB)
	}))
	t.Cleanup(foreign.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.Proto != "HTTP/1.1" {
			t.Errorf("off-origin redirect used %s, want native transport", r.Proto)
		}
		fmt.Fprint(w, fakeNZB)
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.0" {
			t.Errorf("request to %s used %s, want HTTP/1.0", r.URL.Path, r.Proto)
		}
		switch r.URL.Path {
		case "/follow":
			http.Redirect(w, r, "/nzb", http.StatusFound)
		case "/veto":
			http.Redirect(w, r, "/never", http.StatusFound)
		case "/cross-origin":
			http.Redirect(w, r, foreign.URL+"/nzb", http.StatusFound)
		case "/toward-proxy":
			http.Redirect(w, r, "http://192.0.2.1:8080/nzb", http.StatusFound)
		case "/invalid-scheme":
			http.Redirect(w, r, "file:///does-not-exist", http.StatusFound)
		case "/nzb":
			nzbHits.Add(1)
			fmt.Fprint(w, fakeNZB)
		default:
			t.Errorf("unexpected fixture request %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(fixture.Close)
	errVeto := errors.New("test redirect veto")
	base := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			switch req.URL.Path {
			case "/nzb":
				if safefetch.SameOrigin(fixture.URL, req.URL.String()) {
					sameOriginRedirects.Add(1)
				}
			case "/never":
				return errVeto
			}
			return nil
		},
	}
	client := New(selectedImpersonateConfig(fixture.URL), nil, Options{
		HTTPClient: base,
	})
	ctx := t.Context()
	if data, err := client.FetchNZB(ctx, core.Release{NZBURL: fixture.URL + "/follow"}); err != nil || string(data) != fakeNZB {
		t.Fatalf("same-origin redirect: %d bytes, %v", len(data), err)
	}
	if got := sameOriginRedirects.Load(); got != 1 {
		t.Fatalf("same-origin redirects seen by caller = %d, want 1", got)
	}
	for _, tc := range []struct {
		name   string
		target string
		want   error
	}{
		{"caller veto", fixture.URL + "/veto", errVeto},
		{"foreign redirect", fixture.URL + "/cross-origin", safefetch.ErrBlocked},
		{"invalid redirect scheme", fixture.URL + "/invalid-scheme", safefetch.ErrBlocked},
		{"foreign feed URL", foreign.URL + "/nzb", safefetch.ErrBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.FetchNZB(t.Context(), core.Release{NZBURL: tc.target}); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	if data, err := client.FetchNZB(ctx, core.Release{NZBURL: fixture.URL + "/toward-proxy"}); err != nil || string(data) != fakeNZB {
		t.Fatalf("off-origin native proxy route: %d bytes, %v", len(data), err)
	}
	if nzbHits.Load() != 1 || foreignHits.Load() != 0 || proxyHits.Load() != 1 {
		t.Fatalf("request counts: NZB %d, foreign %d, proxy %d", nzbHits.Load(), foreignHits.Load(), proxyHits.Load())
	}
}

func TestImpersonateIndexerRequestLifetime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stallBody bool
		oversize  bool
		timeout   time.Duration
		cancel    bool
		want      error
	}{
		{name: "caller cancellation before headers", cancel: true, want: context.Canceled},
		{name: "client timeout during body", stallBody: true, timeout: 250 * time.Millisecond, want: context.DeadlineExceeded},
		{name: "oversize body returns before server closes", stallBody: true, oversize: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{})
			stopServer := make(chan struct{})
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.stallBody {
					w.Header().Set("Content-Length", "2048")
					w.WriteHeader(http.StatusOK)
					if tc.oversize {
						fmt.Fprint(w, strings.Repeat("x", 256))
					}
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
				}
				close(entered)
				select {
				case <-r.Context().Done():
				case <-stopServer:
				}
			}))
			t.Cleanup(fixture.Close)
			t.Cleanup(func() { close(stopServer) })
			client := New(selectedImpersonateConfig(fixture.URL), nil, Options{
				HTTPClient:  &http.Client{Timeout: tc.timeout},
				MaxNZBBytes: 64,
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := client.FetchNZB(ctx, core.Release{NZBURL: fixture.URL + "/nzb"})
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				select {
				case err := <-done:
					t.Fatalf("request ended before reaching the fixture: %v", err)
				default:
					t.Fatal("request did not reach the fixture")
				}
			}
			if tc.cancel {
				cancel()
			}
			select {
			case err := <-done:
				if tc.oversize {
					if err == nil || !strings.Contains(err.Error(), "response exceeds 64 bytes") {
						t.Fatalf("got %v, want the NZB size error", err)
					}
				} else if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("request did not return while the fixture held the response open")
			}
		})
	}
}

func TestImpersonateIndexerBudgetsAndCache(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var fixtureHits atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixtureHits.Add(1)
		if r.Proto != "HTTP/1.0" {
			t.Errorf("request to %s used %s, want HTTP/1.0", r.URL.Path, r.Proto)
		}
		base := "http://" + r.Host
		if r.URL.Path == "/nzb" {
			fmt.Fprint(w, fakeNZB)
			return
		}
		switch r.URL.Query().Get("t") {
		case "caps":
			fmt.Fprint(w, loadFixture(t, "caps.xml", base))
		case "get":
			fmt.Fprint(w, fakeNZB)
		default:
			fmt.Fprint(w, loadFixture(t, "movie.xml", base))
		}
	}))
	t.Cleanup(fixture.Close)
	cfg := selectedImpersonateConfig(fixture.URL)
	cfg.DailyLimit, cfg.DailyGrabs = 3, 1
	opts := Options{Vault: &testVault{}}
	manager := NewManager(db, []config.Indexer{cfg}, opts)
	t.Cleanup(manager.Close)
	query := core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	results, err := manager.Search(ctx, query)
	if err != nil || len(results) == 0 {
		t.Fatalf("initial search: %d results, %v", len(results), err)
	}
	if got, err := manager.FetchNZB(ctx, results[0]); err != nil || string(got) != fakeNZB {
		t.Fatalf("initial NZB: %d bytes, %v", len(got), err)
	}
	if got := fixtureHits.Load(); got != 3 || !manager.Clients()[0].Exhausted(ctx) {
		t.Fatalf("%d fixture requests, want caps, search and grab with budgets exhausted", got)
	}

	// An independent manager must use the persisted search and NZB caches.
	reloaded := NewManager(db, []config.Indexer{cfg}, opts)
	t.Cleanup(reloaded.Close)
	results, err = reloaded.Search(ctx, query)
	if err != nil || len(results) == 0 {
		t.Fatalf("cached search: %d results, %v", len(results), err)
	}
	if got, err := reloaded.FetchNZB(ctx, results[0]); err != nil || string(got) != fakeNZB {
		t.Fatalf("cached NZB: %d bytes, %v", len(got), err)
	}
	query.Title = "Uncached"
	if _, err := reloaded.Search(ctx, query); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("uncached search: got %v, want exhausted budget", err)
	}
	if got := fixtureHits.Load(); got != 3 {
		t.Fatalf("%d fixture requests after cache replay and refusal, want 3", got)
	}
}
