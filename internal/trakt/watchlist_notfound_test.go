package trakt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// watchlistTestClient is a connected client whose watchlist POSTs are answered
// by answer.
func watchlistTestClient(t *testing.T, answer http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sync/watchlist" && r.URL.Path != "/sync/watchlist/remove" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	c := New(Options{
		Config:          config.Trakt{Enabled: true, ClientID: "cid", ClientSecret: "sec"},
		DB:              db,
		BaseURL:         srv.URL,
		HTTPClient:      srv.Client(),
		Now:             func() time.Time { return now },
		MinPostInterval: -1,
	})
	if err := c.storeTokenResponse(context.Background(), 1, tokenResponse{AccessToken: "acc1", RefreshToken: "ref1", ExpiresIn: 3600, CreatedAt: now.Unix()}, "fan"); err != nil {
		t.Fatal(err)
	}
	return c
}

var watchlistNotFoundTitle = core.Title{
	Key:   core.MovieKey(1881588),
	Type:  core.TypeMovie,
	Title: "Avengers: Endgame Encore",
	Year:  2026,
	IDs:   core.IDs{TMDB: 1881588},
}

// A watchlist response with not_found is its own kind of failure: callers can
// tell it apart from a status or sign-in error by its result type.
func TestSetWatchlistNotFoundIsItsOwnResult(t *testing.T) {
	c := watchlistTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"added":{"movies":0},"not_found":{"movies":[{"title":"Avengers: Endgame Encore","year":2026,"ids":{"tmdb":1881588}}]}}`))
	})
	linked, err := c.SetWatchlist(context.Background(), 1, watchlistNotFoundTitle, true)
	if !linked {
		t.Error("SetWatchlist reported the account unlinked")
	}
	var notFound interface{ WatchlistNotFound() bool }
	if !errors.As(err, &notFound) || !notFound.WatchlistNotFound() {
		t.Fatalf("err = %v, want a not-found result", err)
	}
}

// The exported sentinel is the same result, for callers that compare it.
func TestSetWatchlistNotFoundReturnsSentinel(t *testing.T) {
	c := watchlistTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"added":{"movies":0},"not_found":{"movies":[{"title":"Avengers: Endgame Encore","year":2026,"ids":{"tmdb":1881588}}]}}`))
	})
	_, err := c.SetWatchlist(context.Background(), 1, watchlistNotFoundTitle, true)
	if !errors.Is(err, ErrWatchlistNotFound) {
		t.Fatalf("err = %v, want ErrWatchlistNotFound", err)
	}
}

func TestSetWatchlistNotFoundOnRemovalIsItsOwnResult(t *testing.T) {
	c := watchlistTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"deleted":{"movies":0},"not_found":{"movies":[{"title":"Avengers: Endgame Encore","year":2026,"ids":{"tmdb":1881588}}]}}`))
	})
	_, err := c.SetWatchlist(context.Background(), 1, watchlistNotFoundTitle, false)
	var notFound interface{ WatchlistNotFound() bool }
	if !errors.As(err, &notFound) || !notFound.WatchlistNotFound() {
		t.Fatalf("err = %v, want a not-found result", err)
	}
}

// Success, an empty not_found list and ordinary failures keep their present
// results.
func TestSetWatchlistKeepsOtherAnswersAsBefore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		add     bool
		wantErr bool
	}{
		{"added", http.StatusCreated, `{"added":{"movies":1}}`, true, false},
		{"existing", http.StatusOK, `{"existing":{"movies":1}}`, true, false},
		{"empty not_found list", http.StatusCreated, `{"added":{"movies":1},"not_found":{"movies":[],"shows":[]}}`, true, false},
		{"removed", http.StatusOK, `{"deleted":{"movies":1}}`, false, false},
		{"server error", http.StatusServiceUnavailable, `{"error":"unavailable"}`, true, true},
		{"malformed body", http.StatusCreated, `not json`, true, true},
		{"unrecognized add result", http.StatusCreated, `{"added":{"movies":0}}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := watchlistTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := c.SetWatchlist(context.Background(), 1, watchlistNotFoundTitle, tc.add)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, tc.wantErr)
			}
			var notFound interface{ WatchlistNotFound() bool }
			if errors.As(err, &notFound) && notFound.WatchlistNotFound() {
				t.Fatalf("err = %v is reported as not found", err)
			}
		})
	}
}
