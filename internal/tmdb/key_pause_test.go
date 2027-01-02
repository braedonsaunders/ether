package tmdb

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The answer to an earlier request must not cancel a newer Retry-After.
func TestLateTitleCannotClearKeyWait(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			close(started)
			<-release
			fmt.Fprint(w, "{}")
		case 2:
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(429)
		default:
			fmt.Fprint(w, "{}")
		}
	}))
	defer srv.Close()
	c := testClient(t, srv, "key", WithMaxRetries(0))
	get := func(path string) error { _, err := c.get(t.Context(), path, nil, nil); return err }
	done := make(chan error, 1)
	go func() { done <- get("/movie/1") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first request did not start")
	}
	err := get("/movie/2")
	close(release)
	if first := <-done; first != nil || err == nil {
		t.Fatalf("first=%v second=%v", first, err)
	}
	if err := c.TestKey(t.Context(), "key"); err == nil {
		t.Fatal("test ignored Retry-After")
	}
	if err := get("/movie/3"); err == nil || hits.Load() != 2 {
		t.Fatalf("after late success: %d requests, err %v", hits.Load(), err)
	}
}

func TestRejectedKeyKeepsStoredTitleAvailable(t *testing.T) {
	var hits atomic.Int32
	var refuse atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if refuse.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"status_code":7,"status_message":"Invalid API key"}`)
			return
		}
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	client := func() *Client { return testClient(t, srv, "key", WithCacheDir(dir), WithCacheTTL(time.Hour)) }
	first := client()
	if _, err := first.MovieDetails(t.Context(), 550); err != nil {
		t.Fatal(err)
	}
	first.Close()
	c := client()
	refuse.Store(true)
	for i := range 10 {
		if _, err := c.MovieDetails(t.Context(), int64(600+i)); err == nil {
			t.Fatal("expected refusal")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if title, err := c.MovieDetails(ctx, 550); err != nil || title.Title != "Fjord Harbor" {
		t.Fatalf("stored title %v, err %v", title, err)
	}
	if hits.Load() != 3 {
		t.Fatalf("%d requests, want one stored title and two refusals", hits.Load())
	}
	refuse.Store(false)
	if err := c.TestKey(t.Context(), "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MovieDetails(t.Context(), 700); err == nil {
		t.Fatal("another key cleared the pause")
	}
	if err := c.TestKey(t.Context(), "key"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MovieDetails(t.Context(), 701); err != nil || hits.Load() != 6 {
		t.Fatalf("after passed test: %d requests, err %v", hits.Load(), err)
	}
}

func TestProxyRefusalDoesNotPauseKey(t *testing.T) {
	for _, status := range []int{401, 403} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(status)
			fmt.Fprint(w, "filtered")
		}))
		c := testClient(t, srv, "key")
		for _, path := range []string{"/movie/1", "/movie/2"} {
			_, _ = c.get(t.Context(), path, nil, nil)
		}
		srv.Close()
		if hits.Load() != 2 {
			t.Fatalf("%d: %d requests, want two", status, hits.Load())
		}
	}
}
