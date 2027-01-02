package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/mediacheck"
)

// The media of a session on the server for Live TV goes on through an outage here as
// well, for what the app showed before and nothing else.
func TestRelayedPlaysGoOnInAnOutage(t *testing.T) {
	const good, bad = "account:good", "account:bad"
	down := false
	keeper := mediacheck.Keeper{Down: func() bool { return down }, Alone: func() bool { return true }, Now: time.Now, Window: livetv.LoginPlaceFor}
	var plays relayedPlays
	ask := func(id, credential string) int {
		w := httptest.NewRecorder()
		if !plays.serve(keeper, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			err := mediacheck.Check(r.Context(), "account", func(context.Context) error {
				if credential == bad {
					return http.ErrNoCookie
				}
				return nil
			})
			if err != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
		}), w, httptest.NewRequest(http.MethodGet, "/", nil), id, credential, false) {
			t.Fatal("not served")
		}
		return w.Code
	}
	for _, step := range []struct {
		name, id, credential string
		down, forget         bool
		want                 int
	}{
		{"refused", "b", bad, false, false, http.StatusForbidden},
		{"allowed", "a", good, false, false, http.StatusOK},
		{"in the outage", "a", good, true, false, http.StatusOK},
		{"in the outage, another account", "a", bad, true, false, http.StatusServiceUnavailable},
		{"in the outage, the refused one", "b", bad, true, false, http.StatusServiceUnavailable},
		{"in the outage, a permission has changed", "a", good, true, true, http.StatusServiceUnavailable},
	} {
		if step.forget {
			plays.forget()
		}
		if down = step.down; ask(step.id, step.credential) != step.want {
			t.Fatalf("%s: not %d", step.name, step.want)
		}
	}
	if len(plays.byID) != 1 {
		t.Fatalf("%d plays kept, only one was allowed", len(plays.byID))
	}
}
