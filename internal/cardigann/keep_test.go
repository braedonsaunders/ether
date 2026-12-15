package cardigann

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepDefersLogin(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(map[bool]string{false: "cold", true: "expired"}[warm], func(t *testing.T) {
			site := newPrivateSite(t)
			srv := httptest.NewServer(http.HandlerFunc(site.serve))
			defer srv.Close()
			touched := false
			r := testRunner(t, loadDef(t, "private.yml"), srv.URL, runnerSetup{settings: aliceSettings, lock: func(ctx context.Context, key string) (func(), error) {
				if core.KeepWork(ctx) {
					touched = true
				}
				return func() {}, nil
			}})
			r.setLoggedIn(warm)
			ctx, coverage := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
			q := core.SearchRequest{Type: core.TypeMovie, Title: "Private Film"}
			rows, err := r.Search(ctx, q, nil, nil, nil)
			if touched || site.loginCount() != 0 || !errors.Is(err, core.ErrIndexerHostBusy) || !coverage.Incomplete() || len(rows) != 0 || !r.loginFailedAt.IsZero() {
				t.Fatalf("login lock %v, logins %d, incomplete %v, err %v", touched, site.loginCount(), coverage.Incomplete(), err)
			}
			if logged, _ := r.session(); logged != warm {
				t.Fatal("Keep changed session state")
			}
			rows, err = r.Search(core.WithExplicitPlay(t.Context()), q, nil, nil, nil)
			if err != nil || len(rows) == 0 || site.loginCount() != 1 {
				t.Fatal("Play could not login", err)
			}
			rows, err = r.Search(ctx, q, nil, nil, nil)
			if err != nil || len(rows) == 0 || touched || site.loginCount() != 1 {
				t.Fatal("warm session", err)
			}
		})
	}
}
