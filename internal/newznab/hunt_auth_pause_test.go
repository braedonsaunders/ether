package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A 403 from the indexer's own address also rests (it can be a ban),
// but no owner-facing health word calls it a wrong key.
func TestForbiddenIndexerRestsWithoutWrongKeyLabel(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	c := New(testConfig(srv.URL), db, Options{Vault: &testVault{}})
	rel := core.Release{ID: "test", GUID: "test", Indexer: c.Name()}
	for i := range 5 {
		if _, err := c.FetchNZB(ctx, rel); err == nil {
			t.Fatalf("call %d: want an error", i)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("indexer that answered 403 was asked %d times for 5 grabs, want 1 (then a rest)", got)
	}
	if got := c.refusedHealth(ctx); got != "refused" {
		t.Fatalf("health for a 403-only rest = %q, want \"refused\" (never a wrong key)", got)
	}
	if got := c.Health(ctx); got != "refused" {
		t.Fatalf("Health = %q, want \"refused\"", got)
	}
}

func TestForbiddenClassifiesAsRefusedNotAuthFailed(t *testing.T) {
	for name, err := range map[string]error{
		"http 403":    &APIError{Code: 403, HTTPStatus: 403},
		"backend 403": &AccountRefusedError{Code: 403, Err: errors.New("forbidden")},
		"resting 403": &accountRestError{code: 403},
	} {
		if got := classifyIndexerError(err); got != "refused" {
			t.Errorf("%s: classify = %q, want refused", name, got)
		}
	}
	if got := classifyIndexerError(&APIError{Code: 101, DocumentCode: 101}); got != "auth_failed" {
		t.Errorf("suspended: classify = %q, want auth_failed", got)
	}
	// The document code outranks the HTTP status that carried it.
	if got := classifyIndexerError(&APIError{Code: 100, HTTPStatus: 403, DocumentCode: 100}); got != "auth_failed" {
		t.Errorf("403 carrying document 100: classify = %q, want auth_failed", got)
	}
}

// Hunt (asking without end): an indexer that answers "account suspended"
// (Newznab code 101) or "incorrect API key" (100) has told Ether to stop.
// Ether must pause that account instead of asking again on every later
// search and grab. On 80b84ecae8 there is no auth pause at all: the breaker
// treats the answer as proof the indexer is up (breaker.go transientFailure
// returns false for ErrSourceAuth) and recordRateLimit only runs for quota
// answers, so every call below reaches the indexer.
func TestHuntSuspendedIndexerIsNotAskedAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"suspended", `<error code="101" description="Account suspended"/>`},
		{"wrong key", `<error code="100" description="Incorrect user credentials"/>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := store.OpenMemory(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := New(testConfig(srv.URL), db, Options{Vault: &testVault{}})
			rel := core.Release{ID: "test", GUID: "test", Indexer: c.Name()}
			for i := range 5 {
				if _, err := c.FetchNZB(ctx, rel); err == nil {
					t.Fatalf("call %d: want an error", i)
				}
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("indexer that said stop was asked %d times for 5 grabs, want 1 (then a pause)", got)
			}
		})
	}
}
