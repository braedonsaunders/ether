package plex

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A 401 ends a running play in a Plex app. Only a revoked sign-in gets one: not
// one that could not be looked up.
func TestSignInNobodyCouldRecheckIsNoRefusal(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{{nil, 200}, {frontend.ErrUnauthorized, 401}, {sql.ErrConnDone, 503}, {context.DeadlineExceeded, 503}} {
		w := httptest.NewRecorder()
		stands := answerAcceptance(w, tc.err, func() { writeHTTPError(w, http.StatusUnauthorized) })
		if w.Code != tc.want || stands != (tc.err == nil) {
			t.Errorf("%v: %d, stands %v", tc.err, w.Code, stands)
		}
	}
}
