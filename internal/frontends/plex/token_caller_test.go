package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

type callerAuth struct {
	*fakeAuth
	caller string
}

func (a *callerAuth) Authenticate(ctx context.Context, token string) (*core.User, error) {
	a.caller = clientnet.Caller(ctx).String()
	return a.fakeAuth.Authenticate(ctx, token)
}

// What checking an unknown token costs is bounded per address, so the check has
// to be told whose it is: the client's, also behind a trusted proxy.
func TestTokenCheckLearnsTheClientAddress(t *testing.T) {
	auth := &callerAuth{fakeAuth: &fakeAuth{}}
	f := newFixture(func(d *testServerDeps) { setDepsAuth(d, auth) })
	for _, tc := range []struct{ remote, forwarded, want string }{
		{"198.51.100.4:40000", "", "198.51.100.4"},
		{"127.0.0.1:40000", "203.0.113.7", "203.0.113.7"},
		{"198.51.100.4:40000", "203.0.113.7", "198.51.100.4"}, // not a proxy of ours
	} {
		req := httptest.NewRequest(http.MethodGet, "/library/sections", nil)
		req.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			req.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		req.Header.Set("X-Plex-Token", "unknown")
		f.srv.ServeHTTP(httptest.NewRecorder(), req)
		if auth.caller != tc.want {
			t.Errorf("remote %s forwarded %q: caller %s, want %s", tc.remote, tc.forwarded, auth.caller, tc.want)
		}
	}
}
