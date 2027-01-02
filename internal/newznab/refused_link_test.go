package newznab

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRefusedDownloadKey(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		rest        bool
	}{
		{"old", "&apikey=old", false},
		{"current", "&apikey=secret", true},
		{"no key", "", true},
		{"duplicate", "&apikey=secret&apikey=old", false},
		{"document", "&apikey=secret&ApiKey=old", false},
		{"redirect", "&ApiKey=old", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api" && tc.query != "" && r.URL.RawQuery != "t=get&id=123"+tc.query {
					t.Errorf("submitted link changed")
				}
				switch {
				case tc.name == "redirect" && r.URL.Path == "/api":
					http.Redirect(w, r, "/login", http.StatusFound)
				case tc.name == "document":
					_, _ = w.Write([]byte(`<error code="100" description="incorrect key"/>`))
				default:
					w.WriteHeader(http.StatusUnauthorized)
				}
			}))
			defer srv.Close()
			m := NewManager(nil, []config.Indexer{testConfig(srv.URL)}, Options{})
			defer m.Close()
			_, _, err := m.ResolveArrURL(t.Context(), srv.URL+"/api?t=get&id=123"+tc.query, "Film", core.ProtocolUsenet)
			if err == nil {
				t.Fatal("expected a refusal")
			}
			if got := m.Clients()[0].refusedHealth(t.Context()); (got != "") != tc.rest {
				t.Fatalf("health %q, want rest=%v", got, tc.rest)
			}
		})
	}
}

func TestRefusedSearchAfterPacerWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
		cfg := testConfig("https://site.invalid")
		sent := make(chan string, 1)
		c := New(cfg, nil, Options{UnguardedTransportForTests: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sent <- req.URL.Query().Get("apikey")
			resp := budgetResponse("")
			resp.StatusCode, resp.Request = http.StatusUnauthorized, req
			return resp, nil
		})})
		c.hosts.pacer(hostKey(cfg.URL)).noteHeader(time.Second, paceQuietPeriod)
		if err := c.waitForPacer(ctx, hostKey(cfg.URL)); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := pacedSearchRequest(ctx, c, 1); done <- err }()
		synctest.Wait()
		if len(sent) != 0 {
			t.Fatal("search did not wait")
		}
		cfg.APIKey = "corrected"
		c.UpdateConfig(cfg)
		if err := <-done; err == nil || len(sent) != 1 || <-sent != "secret" {
			t.Fatalf("expected the queued search to be refused: %v", err)
		}
		if got := c.refusedHealth(ctx); got != "" {
			t.Fatalf("old key paused the corrected one: %s", got)
		}
	})
}

func TestNewKeyKeepsItsOwnRetryAfter(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stopBookkeeping := store.TrackBookkeeping(db)
	cfg := testConfig("https://site.invalid")
	now := time.Now()
	var c *Client
	var calls int
	opts := Options{Now: func() time.Time { return now }, UnguardedTransportForTests: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		resp := budgetResponse("")
		resp.Request = req
		if req.URL.Query().Get("apikey") != cfg.APIKey {
			t.Error("wrong request key")
		}
		if calls == 1 {
			cfg.APIKey = "corrected"
			c.UpdateConfig(cfg)
			resp.StatusCode = http.StatusNotFound
			return resp, nil
		}
		if calls == 2 && req.URL.Path != "/api/newznab" {
			t.Errorf("fallback path %s", req.URL.Path)
		}
		resp.StatusCode = http.StatusTooManyRequests
		resp.Header.Set("Retry-After", "3600")
		return resp, nil
	})}
	c = New(cfg, db, opts)
	for i := range 2 {
		if _, err := pacedSearchRequest(ctx, c, i); !errors.Is(err, core.ErrBudgetExhausted) {
			t.Fatalf("search %d: %v", i, err)
		}
	}
	if calls != 3 || !c.rate.until.Equal(now.Add(time.Hour)) {
		t.Fatalf("%d requests, pause %v", calls, c.rate.until.Sub(now))
	}
	c.closeUsage(ctx)
	stopBookkeeping()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if until, err := New(cfg, again, opts).rateLimitUntil(ctx); err != nil || !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("after restart: pause %v, %v", until.Sub(now), err)
	}
}
