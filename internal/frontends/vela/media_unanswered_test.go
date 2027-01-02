package vela

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type scopeAnswer struct {
	scopedTestIdentity
	err error
}

func (s scopeAnswer) GrantScopeCurrent(context.Context, string, frontend.Device) (*frontend.Viewer, error) {
	return nil, s.err
}

// The player ends the film at a 404 and asks again after a 503. The next piece of a running
// film is a 404 when its sign-in is gone, not when nobody could look it up.
func TestNextPieceWhileNobodyCanLookUpTheSignIn(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{frontend.ErrIdentityUnavailable, http.StatusServiceUnavailable},
		{frontend.ErrUnauthorized, http.StatusNotFound},
	} {
		i := &instance{host: frontend.Host{Identity: scopeAnswer{err: tc.err}}, sessions: map[string]*playSession{"film": {id: "film", scope: "scope", device: "tv"}}}
		w := httptest.NewRecorder()
		i.serveMedia(w, httptest.NewRequest(http.MethodGet, "/sessions/media/film/grant/file", nil))
		if w.Code != tc.want || (w.Code == http.StatusServiceUnavailable) != (w.Header().Get("Retry-After") != "") {
			t.Errorf("%v: %d %v, want %d", tc.err, w.Code, w.Header(), tc.want)
		}
	}
}
