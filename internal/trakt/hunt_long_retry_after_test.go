package trakt

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Hunt (asking without end): a 429 whose Retry-After is longer than
// MaxRetryAfter is handed back to the caller and forgotten, so the
// next call asks again at once. A long "wait" must be remembered by
// the client (as Simkl stores backoff_until), even when no single
// call may block for it.
func TestLongRetryAfterIsRememberedAcrossCalls(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := New(Options{
		Config: config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:     db, BaseURL: srv.URL, MaxRetryAfter: time.Second, MinPostInterval: -1,
	})
	for i := range 5 {
		status, _, err := c.do(ctx, http.MethodGet, "/recommendations/movies", nil, "")
		if err != nil || status != http.StatusTooManyRequests {
			t.Fatalf("call %d: status %d err %v, want 429", i, status, err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("Trakt said wait an hour but was asked %d times for 5 calls, want 1", got)
	}
}

// After the rest ends exactly one request goes out; a Trakt that
// refuses forever costs one request per rest, never a storm.
func TestLongRetryAfterEndsWithOneRequest(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	clock := &testClock{t: time.Now()}
	c := New(Options{
		Config: config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:     db, BaseURL: srv.URL, MaxRetryAfter: time.Second, MinPostInterval: -1, Now: clock.now,
	})
	call := func() {
		if status, _, err := c.do(ctx, http.MethodGet, "/recommendations/movies", nil, "viewer-token"); err != nil || status != http.StatusTooManyRequests {
			t.Fatalf("status %d err %v, want 429", status, err)
		}
	}
	call()
	call()
	if got := requests.Load(); got != 1 {
		t.Fatalf("during rest: %d requests, want 1", got)
	}
	// Another viewer's token is not resting.
	if status, _, err := c.do(ctx, http.MethodGet, "/recommendations/movies", nil, "other-token"); err != nil || status != http.StatusTooManyRequests {
		t.Fatalf("other viewer: status %d err %v, want 429 from the wire", status, err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("other viewer did not reach the wire: %d requests, want 2", got)
	}
	clock.add(time.Hour + time.Minute)
	call() // one request after the rest; refused again, a new rest
	call()
	if got := requests.Load(); got != 3 {
		t.Fatalf("after rest: %d requests, want 3 (one per rest)", got)
	}
}

// A watched stop that meets the rest waits it out in the pending
// stop, is not dropped by the usual attempt and age limits, and is
// sent once, after the rest.
func TestStopWaitsOutRestAndIsSentOnce(t *testing.T) {
	ctx := context.Background()
	f := &fakeTrakt{scrobbleSeq: []int{429}}
	c, clock := newRetryClient(t, f, 1)
	// Keep the token from looking expired to the fake clock.
	connectAs(t, c, 1, "etherfan", "acc1")
	if err := c.saveTokens(ctx, Tokens{UserID: 1, AccessToken: "acc1", RefreshToken: "ref1", ExpiresAt: clock.now().Add(48 * time.Hour), Username: "etherfan"}); err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(949)
	c.HandleEvent(ctx, stopEvent(1, key, 0.95, true)) // wire: 429, rest begins
	if pendingStops(c) != 1 {
		t.Fatal("stop not pending after 429")
	}
	// The worker wakes for the first retry, meets the rest, and
	// defers. Far beyond the usual 10-minute expiry, still inside
	// the rest: no request, no drop, no attempt spent.
	clock.add(stopRetrySpace)
	c.retryStops(ctx)
	clock.add(30 * time.Minute)
	c.retryStops(ctx)
	if pendingStops(c) != 1 || len(acceptedStops(f)) != 0 {
		t.Fatalf("during rest: pending %d accepted %v", pendingStops(c), acceptedStops(f))
	}
	clock.add(31 * time.Minute) // past the hour's rest
	c.retryStops(ctx)
	if got := acceptedStops(f); len(got) != 1 || got[0] != 100 {
		t.Fatalf("accepted stops %v, want one at 100 after the rest", got)
	}
	if pendingStops(c) != 0 {
		t.Fatalf("stop still pending after delivery: %d", pendingStops(c))
	}
}
