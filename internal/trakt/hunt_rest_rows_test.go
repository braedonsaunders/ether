package trakt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// Row 1: the very call that earns the 429 is itself a watched mark.
// It went to the wire, so it must still be recognized as deferred
// (a restError), or the worker drops it and the mark is lost.
func TestWatchedMarkThatEarnsThe429IsDeferred(t *testing.T) {
	ctx := context.Background()
	f := &fakeTrakt{historySeq: []int{429}}
	c, _ := newRetryClient(t, f, 1)
	err := c.AddHistory(ctx, 1, core.MovieKey(949), time.Now())
	var rested *restError
	if !errors.As(err, &rested) {
		t.Fatalf("AddHistory on the wire 429: %v, want a restError so the mark waits", err)
	}
}

// Row 2: one resting viewer must not stop another viewer's waiting
// marks, and must not claim and release rows while only resting
// viewers are left.
func TestRestingViewerDoesNotBlockImportQueue(t *testing.T) {
	t.Run("one mark", func(t *testing.T) { checkRestingViewer(t, 1) })
	t.Run("large history", func(t *testing.T) { checkRestingViewer(t, 100) })
}

func checkRestingViewer(t *testing.T, waiting int) {
	ctx := context.Background()
	f := &fakeTrakt{}
	c, clock := newRetryClient(t, f)
	connectAs(t, c, 1, "one", "acc1")
	connectAs(t, c, 2, "two", "acc2")
	if err := c.saveTokens(ctx, Tokens{UserID: 2, AccessToken: "acc2", RefreshToken: "ref-acc2", ExpiresAt: clock.now().Add(48 * time.Hour), Username: "two"}); err != nil {
		t.Fatal(err)
	}
	ev := func(user int64) state.Event {
		return state.Event{Kind: state.EventScrobble, UserID: user, Key: core.MovieKey(949), At: clock.now()}
	}
	for range waiting {
		c.enqueueImport(ev(1))
	}
	c.enqueueImport(ev(2))
	c.noteRest("acc1", false, time.Hour, nil)
	if err := c.drainImports(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	f.mu.Lock()
	got := len(f.history)
	f.mu.Unlock()
	if got != 1 {
		t.Fatalf("history delivered %d, want the non-resting viewer's 1", got)
	}
	var rows, claimed int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trakt_import_queue`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trakt_import_queue WHERE claimed_by<>''`).Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if rows != waiting || claimed != 0 {
		t.Fatalf("queue rows %d claimed %d, want %d resting rows left untouched", rows, claimed, waiting)
	}
}

// Row 3: watched waits out a rest, the viewer marks unwatched right
// after it; the live mark must end up behind the waiting row, so the
// title ends unwatched.
func TestLiveMarkGoesBehindWaitingRowsForSameTitle(t *testing.T) {
	ctx := context.Background()
	f := &fakeTrakt{historySeq: []int{429}}
	c, clock := newRetryClient(t, f, 1)
	if err := c.saveTokens(ctx, Tokens{UserID: 1, AccessToken: "acc1", RefreshToken: "ref1", ExpiresAt: clock.now().Add(48 * time.Hour), Username: "etherfan"}); err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(949)
	// The watched mark earns the rest and waits for it.
	c.processEvent(ctx, state.Event{Kind: state.EventScrobble, UserID: 1, Key: key, At: clock.now()})
	clock.add(time.Hour + time.Minute) // rest over; the queue has not drained yet
	c.processEvent(ctx, state.Event{Kind: state.EventUnscrobble, UserID: 1, Key: key, At: clock.now()})
	if err := c.drainImports(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	f.mu.Lock()
	ops := append([]string(nil), f.syncOps...)
	f.mu.Unlock()
	if len(ops) != 2 || ops[0] != "watched" || ops[1] != "unwatched" {
		t.Fatalf("sync order %v, want [watched unwatched] so the title ends unwatched", ops)
	}
}

// Row 4: a rest earned by a public (tokenless) read must not stop
// sign-in renewal; the oauth calls rest on their own key.
func TestPublicRestDoesNotStopSignIn(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var oauthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			oauthHits.Add(1)
		}
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := New(Options{
		Config: config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:     db, BaseURL: srv.URL, MaxRetryAfter: time.Second, MinPostInterval: -1,
	})
	if status, _, _ := c.do(ctx, http.MethodGet, "/movies/trending", nil, ""); status != http.StatusTooManyRequests {
		t.Fatalf("public read status %d, want 429", status)
	}
	if _, _, err := c.request(ctx, http.MethodPost, "/oauth/token", map[string]string{"grant_type": "refresh_token"}, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := oauthHits.Load(); got != 1 {
		t.Fatalf("sign-in renewal reached the wire %d times, want 1 despite the public rest", got)
	}
}
