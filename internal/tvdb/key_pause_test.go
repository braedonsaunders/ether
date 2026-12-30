package tvdb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/keypause"
)

// A key TheTVDB turns away at login is not presented again for every
// later title: two successive login attempts, then the per-key pause answers.
func TestRejectedKeyLoginIsNotRepeated(t *testing.T) {
	var logins atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logins.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	tr := newTransport()
	tr.baseURL = srv.URL
	c := &Client{transport: tr, snapshots: make(map[string]changeSnapshot)}
	ctx := context.Background()
	// One failed settings test must still let the first title try.
	if _, err := tr.login(keypause.Testing(ctx), "bad-key"); !errors.Is(err, ErrUnauthorized) {
		t.Fatal(err)
	}
	for i := range 4 {
		if _, err := c.token(ctx, "bad-key", false); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("call %d: got %v, want ErrUnauthorized", i, err)
		}
	}
	if got := logins.Load(); got != 2 {
		t.Fatalf("TheTVDB rejected the key but login was tried %d times for 5 calls, want 2", got)
	}
	// A different key starts with a clean sheet.
	if _, err := c.token(ctx, "another-key", false); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("new key: got %v, want ErrUnauthorized from the wire", err)
	}
	if got := logins.Load(); got != 3 {
		t.Fatalf("new key did not reach the wire: %d logins, want 3", got)
	}
	// The owner's own test always asks, even for the paused key.
	if _, err := tr.login(keypause.Testing(ctx), "bad-key"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("test login: got %v, want ErrUnauthorized from the wire", err)
	}
	if got := logins.Load(); got != 4 {
		t.Fatalf("owner test did not reach the wire: %d logins, want 4", got)
	}
}

func TestBearerRefreshBeforeKeyPause(t *testing.T) {
	for _, codes := range [][2]int{{401, 401}, {403, 403}, {403, 401}} {
		var logins, requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/login" {
				logins.Add(1)
				_, _ = w.Write([]byte(`{"status":"success","data":{"token":"bearer"}}`))
				return
			}
			n := requests.Add(1)
			w.WriteHeader(codes[(n-1)%2])
		}))
		tr := newTransport()
		tr.baseURL = srv.URL
		c := &Client{transport: tr, settings: func() (string, string) { return "key", "en" }}
		for _, path := range []string{"/series/1", "/series/2"} {
			if _, err := c.fetchResponse(t.Context(), path); !errors.Is(err, ErrUnauthorized) {
				t.Fatal(err)
			}
		}
		srv.Close()
		if codes[0] == 401 && (logins.Load() != 2 || requests.Load() != 2) {
			t.Fatalf("expected one refresh then pause: %d logins, %d requests", logins.Load(), requests.Load())
		}
		if codes[0] == 403 && requests.Load() != 4 {
			t.Fatalf("%v paused the key after %d requests", codes, requests.Load())
		}
	}
}
